package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1alpha1 "github.com/openshift/api/operator/v1alpha1"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	kubeyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/openshift/cluster-image-registry-operator/pkg/defaults"
	"github.com/openshift/cluster-image-registry-operator/pkg/nodeca"
	"github.com/openshift/cluster-image-registry-operator/pkg/operator"
	"github.com/openshift/cluster-image-registry-operator/pkg/signals"
	"github.com/openshift/cluster-image-registry-operator/pkg/version"
)

var (
	controllerConfig string
	kubeconfig       string
	filesToWatch     []string
)

const (
	defaultBindAddress = ":60000"
	// The serving certificate is injected into the operator pod by the
	// service CA controller.
	defaultCertFile = "/etc/secrets/tls.crt"
	defaultKeyFile  = "/etc/secrets/tls.key"
)

func printVersion() {
	klog.Infof("Cluster Image Registry Operator Version: %s", version.Version)
	klog.Infof("Go Version: %s", runtime.Version())
	klog.Infof("Go OS/Arch: %s/%s", runtime.GOOS, runtime.GOARCH)
}

// readAndParseControllerConfig reads and parses the controller configuration
// file and applies the serving defaults the operator needs. The raw file bytes
// are returned for the restart observer's initial baseline. If path is empty,
// returns default config (for backwards compatibility during migration to
// file-based configuration).
func readAndParseControllerConfig(path string) (*configv1.GenericControllerConfig, []byte, error) {
	config := &configv1.GenericControllerConfig{}

	var content []byte
	if path != "" {
		var err error
		content, err = os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read config file: %w", err)
		}

		if err := kubeyaml.Unmarshal(content, config); err != nil {
			return nil, nil, fmt.Errorf("failed to unmarshal config content: %w", err)
		}
	}

	if err := defaultServingInfo(&config.ServingInfo); err != nil {
		return nil, nil, err
	}

	return config, content, nil
}

// defaultServingInfo fills in the serving values the operator relies on and
// rewrites the bind address into the form library-go's serving options accept.
func defaultServingInfo(servingInfo *configv1.HTTPServingInfo) error {
	if servingInfo.BindAddress == "" {
		servingInfo.BindAddress = defaultBindAddress
	}
	if servingInfo.CertFile == "" {
		servingInfo.CertFile = defaultCertFile
	}
	if servingInfo.KeyFile == "" {
		servingInfo.KeyFile = defaultKeyFile
	}

	bindAddress, err := normalizeBindAddress(servingInfo.BindAddress, servingInfo.BindNetwork)
	if err != nil {
		return err
	}
	servingInfo.BindAddress = bindAddress

	return nil
}

// normalizeBindAddress expands an empty host into an explicit wildcard address.
// library-go's serving options require the host to be a literal IP, while
// net.Listen also accepts ":60000". Go treats the empty host and the
// unspecified address alike, so this preserves the listener behavior the
// operator had before, dual-stack included.
func normalizeBindAddress(bindAddress, bindNetwork string) (string, error) {
	host, port, err := net.SplitHostPort(bindAddress)
	if err != nil {
		return "", fmt.Errorf("invalid bind address %q: %w", bindAddress, err)
	}

	if host == "" {
		if bindNetwork == "tcp6" {
			return net.JoinHostPort("::", port), nil
		}
		return net.JoinHostPort("0.0.0.0", port), nil
	}

	if net.ParseIP(host) == nil {
		return "", fmt.Errorf("invalid bind address %q: host must be an IP address", bindAddress)
	}

	return bindAddress, nil
}

func main() {
	klogFlags := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(klogFlags)
	if logstderr := klogFlags.Lookup("logtostderr"); logstderr != nil {
		_ = logstderr.Value.Set("true")
	}

	watchedFileChanged := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	stopCh := signals.SetupSignalHandler()
	go func() {
		defer cancel()
		select {
		case <-stopCh:
			klog.Infof("Received SIGTERM or SIGINT signal, shutting down the operator.")
		case <-watchedFileChanged:
			klog.Infof("Watched file changed, shutting down the operator.")
		}
	}()

	cmd := &cobra.Command{
		Use:   "cluster-image-registry-operator",
		Short: "OpenShift cluster image registry operator",
		Run: func(cmd *cobra.Command, args []string) {
			config, configContent, err := readAndParseControllerConfig(controllerConfig)
			if err != nil {
				log.Fatal(fmt.Errorf("failed to read config: %w", err))
			}

			// Use the parsed bytes as the watcher's baseline so startup-time file changes are detected.
			var startingFileContent map[string][]byte
			if controllerConfig != "" {
				startingFileContent = map[string][]byte{
					controllerConfig: configContent,
				}
			}

			ctrl := controllercmd.NewController(
				"image-registry-operator",
				func(ctx context.Context, cctx *controllercmd.ControllerContext) error {
					printVersion()

					klog.Infof("Watching files %v...", filesToWatch)
					return operator.RunOperator(ctx, cctx.KubeConfig)
				},
				clock.RealClock{},
			).WithKubeConfigFile(
				kubeconfig, nil,
			).WithComponentNamespace(
				// Set explicitly rather than letting library-go read
				// /var/run/secrets/kubernetes.io/serviceaccount/namespace: with an
				// external control plane that file is written by the control plane
				// operator and carries a trailing newline, naming a namespace that
				// does not exist.
				defaults.ImageRegistryOperatorNamespace,
			).WithLeaderElection(
				configv1.LeaderElection{},
				defaults.ImageRegistryOperatorNamespace,
				"openshift-master-controllers",
			).WithRestartOnChange(
				watchedFileChanged, startingFileContent, filesToWatch...,
			).WithServer(
				config.ServingInfo,
				operatorv1alpha1.DelegatedAuthentication{Disabled: config.Authentication.Disabled},
				operatorv1alpha1.DelegatedAuthorization{Disabled: config.Authorization.Disabled},
			).WithSkipInClusterAuthenticationLookup()

			if err := ctrl.Run(ctx, nil); err != nil {
				log.Fatal(err)
			}
		},
	}

	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "Path to a kubeconfig. Only required if out-of-cluster")
	cmd.Flags().StringArrayVar(&filesToWatch, "files", []string{}, "List of files to watch")
	cmd.Flags().StringVar(&controllerConfig, "config", "", "Path to the controller config file")

	cmd.AddCommand(
		&cobra.Command{
			Use:   "node-ca-sync",
			Short: "Runs the node-ca certificate syncer",
			Long:  "Runs a daemon that keeps /etc/docker/certs.d in sync with /tmp/serviceca",
			Run: func(cmd *cobra.Command, args []string) {
				ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
				defer stop()

				ticker := time.NewTicker(time.Minute)
				for {
					if copied, skipped, trimmed, err := nodeca.SyncCerts(
						"/tmp/serviceca", "/etc/docker/certs.d",
					); err != nil {
						klog.Errorf("syncing certs: %v", err)
					} else {
						klog.Infof("copied: %03d skipped: %03d trimmed: %03d", copied, skipped, trimmed)
					}

					select {
					case <-ticker.C:
					case <-ctx.Done():
						ticker.Stop()
						klog.Info("shutting down node-ca")
						return
					}
				}
			},
		},
	)

	if err := cmd.Execute(); err != nil {
		klog.Errorf("%v", err)
		os.Exit(1)
	}
}
