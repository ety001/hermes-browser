package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Browser.DefaultTimeout != 30000 {
		t.Errorf("expected DefaultTimeout 30000, got %d", cfg.Browser.DefaultTimeout)
	}
	if cfg.Browser.DefaultWaitUntil != "networkidle" {
		t.Errorf("expected DefaultWaitUntil 'networkidle', got %s", cfg.Browser.DefaultWaitUntil)
	}
	if cfg.Browser.ScreenshotFormat != "jpeg" {
		t.Errorf("expected ScreenshotFormat 'jpeg', got %s", cfg.Browser.ScreenshotFormat)
	}
	if cfg.Browser.ScreenshotQuality != 80 {
		t.Errorf("expected ScreenshotQuality 80, got %d", cfg.Browser.ScreenshotQuality)
	}
	if cfg.Browser.MaxContentLength != 500000 {
		t.Errorf("expected MaxContentLength 500000, got %d", cfg.Browser.MaxContentLength)
	}
	if cfg.Logging.Level != "info" {
		t.Errorf("expected Logging Level 'info', got %s", cfg.Logging.Level)
	}
}

func TestConfigYAMLLoading(t *testing.T) {
	// Create a temp config file
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := []byte(`
token: "test-token"
server:
  http:
    bind: "127.0.0.1:19875"
websocket:
  bind: "127.0.0.1:19876"
browser:
  default_wait_until: "load"
  default_timeout: 10000
logging:
  level: "debug"
`)
	if err := os.WriteFile(configPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	if err := cfg.loadFile(configPath); err != nil {
		t.Fatal(err)
	}

	if cfg.Token != "test-token" {
		t.Errorf("expected token 'test-token', got '%s'", cfg.Token)
	}
	if cfg.Server.HTTP.Bind != "127.0.0.1:19875" {
		t.Errorf("expected bind '127.0.0.1:19875', got '%s'", cfg.Server.HTTP.Bind)
	}
	if cfg.WebSocket.Bind != "127.0.0.1:19876" {
		t.Errorf("expected ws bind '127.0.0.1:19876', got '%s'", cfg.WebSocket.Bind)
	}
	if cfg.Browser.DefaultWaitUntil != "load" {
		t.Errorf("expected wait_until 'load', got '%s'", cfg.Browser.DefaultWaitUntil)
	}
	if cfg.Browser.DefaultTimeout != 10000 {
		t.Errorf("expected timeout 10000, got %d", cfg.Browser.DefaultTimeout)
	}
	if cfg.Logging.Level != "debug" {
		t.Errorf("expected log level 'debug', got '%s'", cfg.Logging.Level)
	}
}

func TestEnvOverrides(t *testing.T) {
	os.Setenv("HB_TOKEN", "env-token")
	os.Setenv("HB_SERVER_HTTP_BIND", "0.0.0.0:9999")
	os.Setenv("HB_BROWSER_DEFAULT_TIMEOUT", "5000")
	defer os.Unsetenv("HB_TOKEN")
	defer os.Unsetenv("HB_SERVER_HTTP_BIND")
	defer os.Unsetenv("HB_BROWSER_DEFAULT_TIMEOUT")

	cfg := DefaultConfig()
	cfg.applyEnvOverrides()

	if cfg.Token != "env-token" {
		t.Errorf("expected token 'env-token', got '%s'", cfg.Token)
	}
	if cfg.Server.HTTP.Bind != "0.0.0.0:9999" {
		t.Errorf("expected http bind '0.0.0.0:9999', got '%s'", cfg.Server.HTTP.Bind)
	}
	if cfg.Browser.DefaultTimeout != 5000 {
		t.Errorf("expected timeout 5000, got %d", cfg.Browser.DefaultTimeout)
	}
}

func TestTokenResolution(t *testing.T) {
	// Test: HTTP token falls back to top-level token
	cfg := DefaultConfig()
	cfg.Token = "top-token"
	cfg.resolveTokens()

	if cfg.GetHTTPToken() != "top-token" {
		t.Errorf("expected HTTP token 'top-token', got '%s'", cfg.GetHTTPToken())
	}
	if cfg.GetWebSocketToken() != "top-token" {
		t.Errorf("expected WS token 'top-token', got '%s'", cfg.GetWebSocketToken())
	}

	// Test: per-transport token overrides top-level
	cfg.Server.HTTP.Token = "http-specific"
	cfg.WebSocket.Token = "ws-specific"
	cfg.resolveTokens()

	if cfg.GetHTTPToken() != "http-specific" {
		t.Errorf("expected HTTP token 'http-specific', got '%s'", cfg.GetHTTPToken())
	}
	if cfg.GetWebSocketToken() != "ws-specific" {
		t.Errorf("expected WS token 'ws-specific', got '%s'", cfg.GetWebSocketToken())
	}
}

func TestIsStdinPipe(t *testing.T) {
	// In test environment, stdin is typically a pipe or not connected
	// Just verify the function doesn't panic
	_ = IsStdinPipe()
}

func TestDefaultConfigInputLease(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.InputLease.DefaultTTLSecs != 120 {
		t.Errorf("expected InputLease DefaultTTLSecs 120, got %d", cfg.InputLease.DefaultTTLSecs)
	}
	if cfg.InputLease.MaxTTLSecs != 600 {
		t.Errorf("expected InputLease MaxTTLSecs 600, got %d", cfg.InputLease.MaxTTLSecs)
	}
	if cfg.InputLease.MaxWaitSecs != 30 {
		t.Errorf("expected InputLease MaxWaitSecs 30, got %d", cfg.InputLease.MaxWaitSecs)
	}
	if cfg.InputLease.Mode != "off" {
		t.Errorf("expected InputLease Mode 'off', got '%s'", cfg.InputLease.Mode)
	}
}

func TestInputLeaseEnvOverrides(t *testing.T) {
	os.Setenv("HB_INPUT_LEASE_DEFAULT_TTL_S", "300")
	os.Setenv("HB_INPUT_LEASE_MAX_TTL_S", "900")
	os.Setenv("HB_INPUT_LEASE_MAX_WAIT_S", "15")
	os.Setenv("HB_INPUT_LEASE_MODE", "advisory")
	defer os.Unsetenv("HB_INPUT_LEASE_DEFAULT_TTL_S")
	defer os.Unsetenv("HB_INPUT_LEASE_MAX_TTL_S")
	defer os.Unsetenv("HB_INPUT_LEASE_MAX_WAIT_S")
	defer os.Unsetenv("HB_INPUT_LEASE_MODE")

	cfg := DefaultConfig()
	cfg.applyEnvOverrides()

	if cfg.InputLease.DefaultTTLSecs != 300 {
		t.Errorf("expected InputLease DefaultTTLSecs 300, got %d", cfg.InputLease.DefaultTTLSecs)
	}
	if cfg.InputLease.MaxTTLSecs != 900 {
		t.Errorf("expected InputLease MaxTTLSecs 900, got %d", cfg.InputLease.MaxTTLSecs)
	}
	if cfg.InputLease.MaxWaitSecs != 15 {
		t.Errorf("expected InputLease MaxWaitSecs 15, got %d", cfg.InputLease.MaxWaitSecs)
	}
	if cfg.InputLease.Mode != "advisory" {
		t.Errorf("expected InputLease Mode 'advisory', got '%s'", cfg.InputLease.Mode)
	}
}

func TestInputLeaseEnvInvalidModeRejected(t *testing.T) {
	os.Setenv("HB_INPUT_LEASE_MODE", "bogus")
	defer os.Unsetenv("HB_INPUT_LEASE_MODE")

	cfg := DefaultConfig()
	cfg.applyEnvOverrides()
	if cfg.InputLease.Mode != "bogus" {
		t.Fatalf("expected InputLease Mode 'bogus' from env, got '%s'", cfg.InputLease.Mode)
	}
	if err := cfg.validateInputLease(); err == nil {
		t.Error("expected validation error for env-provided invalid mode, got nil")
	}
}

func TestInputLeaseInvalidModeRejected(t *testing.T) {
	for _, mode := range []string{"enforce", "OFF", "on", ""} {
		cfg := DefaultConfig()
		cfg.InputLease.Mode = mode
		err := cfg.validateInputLease()
		if err == nil {
			t.Errorf("expected error for mode %q, got nil", mode)
			continue
		}
		// The message must name both the offending value and the legal ones.
		if !strings.Contains(err.Error(), mode) || !strings.Contains(err.Error(), "advisory") {
			t.Errorf("error for mode %q should mention value and legal modes, got: %v", mode, err)
		}
	}
}

func TestInputLeaseNonPositiveRejected(t *testing.T) {
	cases := []struct {
		label string
		field string
		apply func(l *InputLeaseConfig)
	}{
		{"zero default_ttl_s", "default_ttl_s", func(l *InputLeaseConfig) { l.DefaultTTLSecs = 0 }},
		{"negative default_ttl_s", "default_ttl_s", func(l *InputLeaseConfig) { l.DefaultTTLSecs = -1 }},
		{"zero max_ttl_s", "max_ttl_s", func(l *InputLeaseConfig) { l.MaxTTLSecs = 0 }},
		{"negative max_ttl_s", "max_ttl_s", func(l *InputLeaseConfig) { l.MaxTTLSecs = -10 }},
		{"zero max_wait_s", "max_wait_s", func(l *InputLeaseConfig) { l.MaxWaitSecs = 0 }},
		{"negative max_wait_s", "max_wait_s", func(l *InputLeaseConfig) { l.MaxWaitSecs = -5 }},
	}
	for _, tc := range cases {
		cfg := DefaultConfig()
		tc.apply(&cfg.InputLease)
		if err := cfg.validateInputLease(); err == nil {
			t.Errorf("expected error for %s, got nil", tc.label)
		} else if !strings.Contains(err.Error(), tc.field) {
			t.Errorf("error for %s should name the field, got: %v", tc.label, err)
		}
	}
}

func TestInputLeaseYAMLLoading(t *testing.T) {
	// Create a temp config file
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := []byte(`
input_lease:
  default_ttl_s: 90
  max_ttl_s: 450
  max_wait_s: 20
  mode: advisory
`)
	if err := os.WriteFile(configPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	if err := cfg.loadFile(configPath); err != nil {
		t.Fatal(err)
	}

	if cfg.InputLease.DefaultTTLSecs != 90 {
		t.Errorf("expected InputLease DefaultTTLSecs 90, got %d", cfg.InputLease.DefaultTTLSecs)
	}
	if cfg.InputLease.MaxTTLSecs != 450 {
		t.Errorf("expected InputLease MaxTTLSecs 450, got %d", cfg.InputLease.MaxTTLSecs)
	}
	if cfg.InputLease.MaxWaitSecs != 20 {
		t.Errorf("expected InputLease MaxWaitSecs 20, got %d", cfg.InputLease.MaxWaitSecs)
	}
	if cfg.InputLease.Mode != "advisory" {
		t.Errorf("expected InputLease Mode 'advisory', got '%s'", cfg.InputLease.Mode)
	}
}

// Helper: loadFile loads config from a specific path for testing.
func (c *Config) loadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, c)
}
