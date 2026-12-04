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

const bindAddressLookupTimeout = 5 * time.Second

func printVersion() {
	klog.Infof("Cluster Image Registry Operator Version: %s", version.Version)
	klog.Infof("Go Version: %s", runtime.Version())
	klog.Infof("Go OS/Arch: %s/%s", runtime.GOOS, runtime.GOARCH)
}

// readAndParseControllerConfig reads and parses the controller configuration file.
// The raw file bytes are returned for the restart observer's initial baseline.
// If path is empty, returns default config (for backwards compatibility during
// migration to file-based configuration).
func readAndParseControllerConfig(path string) (*configv1.GenericControllerConfig, []byte, error) {
	config := &configv1.GenericControllerConfig{
		ServingInfo: configv1.HTTPServingInfo{
			ServingInfo: configv1.ServingInfo{
				BindAddress: ":60000",
			},
		},
	}
	if path == "" {
		return config, nil, nil
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read config file: %w", err)
	}

	if err := kubeyaml.Unmarshal(content, config); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal config content: %w", err)
	}

	// make sure we always have a bind address present in the config. This
	// is just for the case where the config has an explicitly empty
	// bindAddress value.
	if config.ServingInfo.BindAddress == "" {
		config.ServingInfo.BindAddress = ":60000"
	}

	return config, content, nil
}

// normalizeBindAddress converts bind addresses accepted by net.Listen but not
// by library-go's serving options to an IP address and port.
func normalizeBindAddress(ctx context.Context, bindAddress, bindNetwork string) (string, error) {
	host, port, err := net.SplitHostPort(bindAddress)
	if err != nil {
		return "", fmt.Errorf("invalid bind address %q: %w", bindAddress, err)
	}

	if host == "" {
		// Preserve the generic tcp listener's dual-stack wildcard behavior.
		host = "0.0.0.0"
		if bindNetwork == "tcp6" {
			host = "::"
		}
		return net.JoinHostPort(host, port), nil
	}

	if net.ParseIP(host) != nil {
		return bindAddress, nil
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("failed to resolve bind address host %q: %w", host, err)
	}

	lookupNetwork := "ip"
	switch bindNetwork {
	case "tcp4":
		lookupNetwork = "ip4"
	case "tcp6":
		lookupNetwork = "ip6"
	}

	lookupCtx, cancel := context.WithTimeout(ctx, bindAddressLookupTimeout)
	defer cancel()

	ips, err := net.DefaultResolver.LookupIP(lookupCtx, lookupNetwork, host)
	if err != nil {
		return "", fmt.Errorf("failed to resolve bind address host %q: %w", host, err)
	}
	ip, err := selectBindIP(ips, bindNetwork)
	if err != nil {
		return "", fmt.Errorf("failed to resolve bind address host %q: %w", host, err)
	}

	return net.JoinHostPort(ip.String(), port), nil
}

// selectBindIP selects the address family requested by BindNetwork. With the
// default tcp network, prefer IPv4 as net.Listen does, then fall back to IPv6.
// library-go's serving options accept only one bind IP, so a multi-address
// hostname must be reduced to one address.
func selectBindIP(ips []net.IP, bindNetwork string) (net.IP, error) {
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses found")
	}

	switch bindNetwork {
	case "tcp4":
		for _, ip := range ips {
			if ip.To4() != nil {
				return ip, nil
			}
		}
		return nil, fmt.Errorf("no IPv4 addresses found")
	case "tcp6":
		for _, ip := range ips {
			if ip.To4() == nil {
				return ip, nil
			}
		}
		return nil, fmt.Errorf("no IPv6 addresses found")
	default:
		for _, ip := range ips {
			if ip.To4() != nil {
				return ip, nil
			}
		}
		return ips[0], nil
	}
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

			config.ServingInfo.BindAddress, err = normalizeBindAddress(ctx, config.ServingInfo.BindAddress, config.ServingInfo.BindNetwork)
			if err != nil {
				log.Fatal(fmt.Errorf("failed to normalize bind address: %w", err))
			}

			// The serving certificate is injected into the operator pod by the
			// service CA controller.
			config.ServingInfo.CertFile = "/etc/secrets/tls.crt"
			config.ServingInfo.KeyFile = "/etc/secrets/tls.key"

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
