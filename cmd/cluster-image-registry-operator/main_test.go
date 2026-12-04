package main

import (
	"context"
	"errors"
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
			name: "partial config with only bind address",
			configContent: `apiVersion: config.openshift.io/v1
kind: GenericControllerConfig
servingInfo:
  bindAddress: "localhost:9090"
`,
			expected: &configv1.GenericControllerConfig{
				ServingInfo: configv1.HTTPServingInfo{
					ServingInfo: configv1.ServingInfo{
						BindAddress: "localhost:9090",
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
						BindAddress:   ":60000",
						MinTLSVersion: "VersionTLS12",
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
						BindAddress: ":60000",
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
		name         string
		bindAddress  string
		bindNetwork  string
		wantAddress  string
		wantLoopback bool
		wantError    bool
	}{
		{
			name:        "empty host binds to all interfaces",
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
			name:         "hostname resolves to loopback IP",
			bindAddress:  "localhost:60000",
			wantLoopback: true,
		},
		{
			name:        "missing port is rejected",
			bindAddress: "localhost",
			wantError:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeBindAddress(context.Background(), tc.bindAddress, tc.bindNetwork)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected error but got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tc.wantLoopback {
				host, port, err := net.SplitHostPort(got)
				if err != nil {
					t.Fatalf("normalized address is invalid: %v", err)
				}
				ip := net.ParseIP(host)
				if ip == nil || !ip.IsLoopback() {
					t.Errorf("expected a loopback IP, got %q", host)
				}
				if port != "60000" {
					t.Errorf("expected port 60000, got %q", port)
				}
				return
			}

			if got != tc.wantAddress {
				t.Errorf("normalizeBindAddress() = %q, want %q", got, tc.wantAddress)
			}
		})
	}
}

func Test_normalizeBindAddress_cancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := normalizeBindAddress(ctx, "localhost:60000", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
}

func Test_selectBindIP(t *testing.T) {
	ipv4 := net.ParseIP("192.0.2.1")
	ipv6 := net.ParseIP("2001:db8::1")
	testCases := []struct {
		name        string
		ips         []net.IP
		bindNetwork string
		wantIP      net.IP
		wantError   bool
	}{
		{
			name:   "default tcp prefers IPv4 when both families are returned",
			ips:    []net.IP{ipv6, ipv4},
			wantIP: ipv4,
		},
		{
			name:        "tcp4 selects IPv4",
			ips:         []net.IP{ipv6, ipv4},
			bindNetwork: "tcp4",
			wantIP:      ipv4,
		},
		{
			name:        "tcp6 selects IPv6",
			ips:         []net.IP{ipv4, ipv6},
			bindNetwork: "tcp6",
			wantIP:      ipv6,
		},
		{
			name:   "default tcp falls back to IPv6 when IPv4 is unavailable",
			ips:    []net.IP{ipv6},
			wantIP: ipv6,
		},
		{
			name:        "tcp4 rejects an IPv6-only result",
			ips:         []net.IP{ipv6},
			bindNetwork: "tcp4",
			wantError:   true,
		},
		{
			name:        "tcp6 rejects an IPv4-only result",
			ips:         []net.IP{ipv4},
			bindNetwork: "tcp6",
			wantError:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectBindIP(tc.ips, tc.bindNetwork)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected error but got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !got.Equal(tc.wantIP) {
				t.Errorf("selectBindIP() = %q, want %q", got, tc.wantIP)
			}
		})
	}
}
