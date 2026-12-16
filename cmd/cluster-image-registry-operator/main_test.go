package main

import (
	"net"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	configv1 "github.com/openshift/api/config/v1"
)

func Test_readAndParseControllerConfig(t *testing.T) {
	testCases := []struct {
		name          string
		configContent string
		expected      *configv1.GenericControllerConfig
		expectError   bool
	}{
		{
			name: "valid config with bind address and TLS version",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "0.0.0.0:8443"
  minTLSVersion: VersionTLS12
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress:   "0.0.0.0:8443",
						MinTLSVersion: "VersionTLS12",
						CertInfo:      configv1.CertInfo{CertFile: defaultCertFile, KeyFile: defaultKeyFile},
					},
				},
			},
			expectError: false,
		},
		{
			name:          "invalid YAML returns error",
			configContent: `this is not valid yaml: [[[`,
			expectError:   true,
		},
		{
			name: "non-IP bind address host is rejected",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "localhost:9090"
`,
			expectError: true,
		},
		{
			name: "configured certificate paths are preserved",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "0.0.0.0:8443"
  certFile: /custom/tls.crt
  keyFile: /custom/tls.key
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress: "0.0.0.0:8443",
						CertInfo:    configv1.CertInfo{CertFile: "/custom/tls.crt", KeyFile: "/custom/tls.key"},
					},
				},
			},
			expectError: false,
		},
		{
			name: "config with cipher suites",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "0.0.0.0:8443"
  minTLSVersion: VersionTLS13
  cipherSuites:
  - TLS_AES_128_GCM_SHA256
  - TLS_AES_256_GCM_SHA384
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress:   "0.0.0.0:8443",
						MinTLSVersion: "VersionTLS13",
						CipherSuites: []string{
							"TLS_AES_128_GCM_SHA256",
							"TLS_AES_256_GCM_SHA384",
						},
						CertInfo: configv1.CertInfo{CertFile: defaultCertFile, KeyFile: defaultKeyFile},
					},
				},
			},
			expectError: false,
		},
		{
			name: "config with multiple TLS settings",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "127.0.0.1:6443"
  minTLSVersion: VersionTLS13
  cipherSuites:
  - TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress:   "127.0.0.1:6443",
						MinTLSVersion: "VersionTLS13",
						CipherSuites: []string{
							"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
						},
						CertInfo: configv1.CertInfo{CertFile: defaultCertFile, KeyFile: defaultKeyFile},
					},
				},
			},
			expectError: false,
		},
		{
			name: "empty bind address",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: ""
  minTLSVersion: VersionTLS12
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress:   "0.0.0.0:60000",
						MinTLSVersion: "VersionTLS12",
						CertInfo:      configv1.CertInfo{CertFile: defaultCertFile, KeyFile: defaultKeyFile},
					},
				},
			},
			expectError: false,
		},
		{
			name:          "no config path",
			configContent: "",
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress: "0.0.0.0:60000",
						CertInfo:    configv1.CertInfo{CertFile: defaultCertFile, KeyFile: defaultKeyFile},
					},
				},
			},
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var configPath string
			if tc.configContent == "" {
				configPath = ""
			} else {
				tmpFile, err := os.CreateTemp("", "config-*.yaml")
				if err != nil {
					t.Fatalf("failed to create temp file: %v", err)
				}
				defer os.Remove(tmpFile.Name())

				if _, err := tmpFile.Write([]byte(tc.configContent)); err != nil {
					t.Fatalf("failed to write temp file: %v", err)
				}
				tmpFile.Close()
				configPath = tmpFile.Name()
			}

			config, content, err := readAndParseControllerConfig(configPath)

			if tc.expectError {
				if err == nil {
					t.Error("expected error but got none")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(content) != tc.configContent {
				t.Errorf("config content = %q, want %q", content, tc.configContent)
			}

			if config == nil {
				t.Fatal("expected config, got nil")
			}

			if diff := cmp.Diff(tc.expected.ServingInfo, config.ServingInfo); diff != "" {
				t.Errorf("ServingInfo mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func Test_readAndParseControllerConfig_nonExistentFile(t *testing.T) {
	_, _, err := readAndParseControllerConfig("/nonexistent/file.yaml")
	if err == nil {
		t.Error("expected error for non-existent file")
	}
}

func Test_normalizeBindAddress(t *testing.T) {
	testCases := []struct {
		name        string
		bindAddress string
		bindNetwork string
		wantAddress string
		wantError   bool
	}{
		{
			name:        "empty host binds to the dual-stack wildcard",
			bindAddress: ":60000",
			wantAddress: "0.0.0.0:60000",
		},
		{
			name:        "IPv4 address is preserved",
			bindAddress: "127.0.0.1:60000",
			wantAddress: "127.0.0.1:60000",
		},
		{
			name:        "IPv6 address is preserved",
			bindAddress: "[::1]:60000",
			wantAddress: "[::1]:60000",
		},
		{
			name:        "IPv6 wildcard is used for tcp6",
			bindAddress: ":60000",
			bindNetwork: "tcp6",
			wantAddress: "[::]:60000",
		},
		{
			name:        "IPv4 wildcard is used for tcp4",
			bindAddress: ":60000",
			bindNetwork: "tcp4",
			wantAddress: "0.0.0.0:60000",
		},
		{
			name:        "hostname is rejected",
			bindAddress: "localhost:60000",
			wantError:   true,
		},
		{
			name:        "missing port is rejected",
			bindAddress: "0.0.0.0",
			wantError:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeBindAddress(tc.bindAddress, tc.bindNetwork)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected error but got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantAddress {
				t.Errorf("normalizeBindAddress() = %q, want %q", got, tc.wantAddress)
			}
		})
	}
}

// Test_normalizeBindAddress_wildcardIsDualStack pins the behavior the wildcard
// rewrite relies on: Go treats the unspecified IPv4 address as a wildcard, so
// it listens on a dual-stack socket exactly as an empty host does.
func Test_normalizeBindAddress_wildcardIsDualStack(t *testing.T) {
	normalized, err := normalizeBindAddress(":0", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	listener, err := net.Listen("tcp", normalized)
	if err != nil {
		t.Fatalf("failed to listen on %q: %v", normalized, err)
	}
	defer listener.Close()

	host, _, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("unexpected listener address %q: %v", listener.Addr(), err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsUnspecified() {
		t.Fatalf("expected a wildcard listener address, got %q", listener.Addr())
	}
}
