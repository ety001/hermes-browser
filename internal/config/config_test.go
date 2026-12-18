package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestMain points HOME at a throwaway directory for the whole test binary.
// resolveTokens writes ~/.hermes-browser/.token whenever no token is
// configured, so a test that loads a config without one — or a code change
// that makes a test's token disappear — must not be able to touch the
// developer's real home. Tests that exercise the ~/.hermes-browser/config.yaml
// level set HOME themselves (t.Setenv) on top of this.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "hermes-browser-config-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: cannot create a throwaway HOME: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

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
	// t.Setenv restores the previous value when the test ends.
	t.Setenv("HB_INPUT_LEASE_DEFAULT_TTL_S", "300")
	t.Setenv("HB_INPUT_LEASE_MAX_TTL_S", "900")
	t.Setenv("HB_INPUT_LEASE_MAX_WAIT_S", "15")
	t.Setenv("HB_INPUT_LEASE_MODE", "advisory")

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
	t.Setenv("HB_INPUT_LEASE_MODE", "bogus")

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
	// Mode is case-sensitive and takes the lower-case literals only:
	// "Strict", "OFF" and the YAML-1.1-style "on" are all typos.
	for _, mode := range []string{"enforce", "OFF", "on", "Strict", "Advisory", " off", ""} {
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

var defaultInputLease = InputLeaseConfig{DefaultTTLSecs: 120, MaxTTLSecs: 600, MaxWaitSecs: 30, Mode: "off"}

func leaseConfig(defaultTTLSecs, maxTTLSecs, maxWaitSecs int, mode string) InputLeaseConfig {
	return InputLeaseConfig{DefaultTTLSecs: defaultTTLSecs, MaxTTLSecs: maxTTLSecs, MaxWaitSecs: maxWaitSecs, Mode: mode}
}

// inputLeaseEnvVars are the environment variables applyEnvOverrides reads
// for input_lease.
var inputLeaseEnvVars = []string{
	"HB_INPUT_LEASE_DEFAULT_TTL_S",
	"HB_INPUT_LEASE_MAX_TTL_S",
	"HB_INPUT_LEASE_MAX_WAIT_S",
	"HB_INPUT_LEASE_MODE",
}

// clearInputLeaseEnv neutralizes any HB_INPUT_LEASE_* inherited from the
// developer's shell (applyEnvOverrides treats "" as "not set"). t.Setenv
// restores the original values when the test ends.
func clearInputLeaseEnv(t *testing.T) {
	t.Helper()
	for _, k := range inputLeaseEnvVars {
		t.Setenv(k, "")
	}
}

// loadInputLease mirrors the input_lease-relevant sequence of Load() —
// defaults, then the YAML file, then applyEnvOverridesAndValidate — without
// its command-line parsing and token resolution. env holds the
// HB_INPUT_LEASE_* values to apply on top of the file.
func loadInputLease(t *testing.T, yamlText string, env map[string]string) (InputLeaseConfig, error) {
	t.Helper()
	clearInputLeaseEnv(t)
	for k, v := range env {
		t.Setenv(k, v)
	}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlText), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := cfg.loadFile(configPath); err != nil {
		return InputLeaseConfig{}, err
	}
	if err := cfg.applyEnvOverridesAndValidate(); err != nil {
		return InputLeaseConfig{}, err
	}
	return cfg.InputLease, nil
}

// TestLoadLegacyConfigWithoutInputLease runs the real Load() on a config
// file shaped like the ones deployed before input_lease existed: no
// input_lease section at all. It must load with the defaults instead of
// being stopped by the validation Load() runs afterwards, and an
// environment override still applies on top of the file.
//
// Load() finds its file through -c or HERMES_BROWSER_CONFIG, and Load()
// itself re-registers the -c flag on every call, so Load() may still be
// called at most once per test process. This is that one call; the tests
// that load a config more than once go through LoadFrom (P1-7).
func TestLoadLegacyConfigWithoutInputLease(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`
token: "legacy-token"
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

	t.Setenv("HERMES_BROWSER_CONFIG", configPath)
	// A fixed token keeps resolveTokens from generating ~/.hermes-browser/.token.
	t.Setenv("HB_TOKEN", "legacy-token")
	clearInputLeaseEnv(t)
	t.Setenv("HB_INPUT_LEASE_MAX_WAIT_S", "5")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("legacy config without input_lease must still load, got: %v", err)
	}
	// The three fields neither the file nor the environment mentions keep
	// their defaults; the one the environment sets is overridden.
	if want := leaseConfig(120, 600, 5, "off"); cfg.InputLease != want {
		t.Errorf("expected InputLease %+v, got %+v", want, cfg.InputLease)
	}
}

// TestInputLeaseYAMLMissingFieldsKeepDefaults covers config files that
// predate input_lease or set only some of its fields: every field absent
// from the file keeps its default, so validation never rejects them.
func TestInputLeaseYAMLMissingFieldsKeepDefaults(t *testing.T) {
	cases := []struct {
		label string
		yaml  string
		want  InputLeaseConfig
	}{
		{
			label: "no input_lease section",
			yaml:  "token: \"x\"\nlogging:\n  level: debug\n",
			want:  defaultInputLease,
		},
		{label: "empty section", yaml: "input_lease: {}\n", want: defaultInputLease},
		{label: "null section", yaml: "input_lease:\n", want: defaultInputLease},
		{label: "only mode", yaml: "input_lease:\n  mode: strict\n", want: leaseConfig(120, 600, 30, "strict")},
		{label: "only default_ttl_s", yaml: "input_lease:\n  default_ttl_s: 90\n", want: leaseConfig(90, 600, 30, "off")},
		{label: "mode without a value", yaml: "input_lease:\n  mode:\n", want: defaultInputLease},
		{
			// The plan's example (docs/PLAN-INPUT-LEASE.md §3.4). `off` is
			// unquoted: a YAML 1.1 parser reads that as a boolean, so this
			// pins that yaml.v3 keeps it the string "off".
			label: "plan example with unquoted off",
			yaml: "input_lease:\n" +
				"  default_ttl_s: 120      # 默认租期\n" +
				"  max_ttl_s: 600\n" +
				"  max_wait_s: 30          # 服务端单次阻塞上限\n" +
				"  mode: off               # off | advisory | strict\n",
			want: defaultInputLease,
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			got, err := loadInputLease(t, tc.yaml, nil)
			if err != nil {
				t.Fatalf("expected the config to load and validate, got: %v", err)
			}
			if got != tc.want {
				t.Errorf("expected InputLease %+v, got %+v", tc.want, got)
			}
		})
	}
}

// TestInputLeaseYAMLInvalidRejected covers invalid values that come from the
// file itself.
func TestInputLeaseYAMLInvalidRejected(t *testing.T) {
	cases := []struct {
		label   string
		yaml    string
		wantSub string
	}{
		{"capitalised mode", "input_lease:\n  mode: Strict\n", `input_lease.mode must be one of off, advisory, strict, got "Strict"`},
		{"zero default_ttl_s", "input_lease:\n  default_ttl_s: 0\n", "input_lease.default_ttl_s must be positive, got 0"},
		{"negative max_ttl_s", "input_lease:\n  max_ttl_s: -10\n", "input_lease.max_ttl_s must be positive, got -10"},
		{"zero max_wait_s", "input_lease:\n  max_wait_s: 0\n", "input_lease.max_wait_s must be positive, got 0"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			_, err := loadInputLease(t, tc.yaml, nil)
			if err == nil {
				t.Fatal("expected a validation error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error should contain %q, got: %v", tc.wantSub, err)
			}
		})
	}
}

// TestInputLeaseEnvAppliedAfterYAML pins the precedence and the two
// environment conventions: a non-integer value is ignored the same way as
// HB_BROWSER_DEFAULT_TIMEOUT, while a value that does parse is subject to
// the same validation as a file value.
func TestInputLeaseEnvAppliedAfterYAML(t *testing.T) {
	const yamlText = "input_lease:\n  default_ttl_s: 90\n  max_ttl_s: 450\n  max_wait_s: 20\n  mode: advisory\n"

	t.Run("env overrides only the fields it sets", func(t *testing.T) {
		got, err := loadInputLease(t, yamlText, map[string]string{"HB_INPUT_LEASE_MAX_WAIT_S": "5"})
		if err != nil {
			t.Fatal(err)
		}
		if want := leaseConfig(90, 450, 5, "advisory"); got != want {
			t.Errorf("expected InputLease %+v, got %+v", want, got)
		}
	})

	t.Run("non-integer env value is ignored", func(t *testing.T) {
		got, err := loadInputLease(t, yamlText, map[string]string{"HB_INPUT_LEASE_MAX_TTL_S": "abc"})
		if err != nil {
			t.Fatal(err)
		}
		if want := leaseConfig(90, 450, 20, "advisory"); got != want {
			t.Errorf("expected the YAML value to survive a non-integer env value, %+v, got %+v", want, got)
		}
	})

	t.Run("invalid env mode replaces the valid YAML mode and is rejected", func(t *testing.T) {
		_, err := loadInputLease(t, yamlText, map[string]string{"HB_INPUT_LEASE_MODE": "Strict"})
		if err == nil || !strings.Contains(err.Error(), `got "Strict"`) {
			t.Errorf("expected the env-provided mode to be rejected, got: %v", err)
		}
	})

	t.Run("non-positive env value is rejected", func(t *testing.T) {
		cases := []struct{ key, value, field string }{
			{"HB_INPUT_LEASE_DEFAULT_TTL_S", "0", "default_ttl_s"},
			{"HB_INPUT_LEASE_MAX_TTL_S", "-5", "max_ttl_s"},
			{"HB_INPUT_LEASE_MAX_WAIT_S", "0", "max_wait_s"},
		}
		for _, tc := range cases {
			_, err := loadInputLease(t, yamlText, map[string]string{tc.key: tc.value})
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("%s=%s: expected a validation error naming %s, got: %v", tc.key, tc.value, tc.field, err)
			}
		}
	})
}

// Helper: loadFile loads config from a specific path for testing.
func (c *Config) loadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, c)
}

// --- P1-7: ResolveConfigPath / LoadFrom (no command-line parsing) ---
//
// Load() may still be called at most once per test process (its -c flag
// registration plus flag.Parse), so every test below exercises the split
// functions instead.

func TestResolveConfigPathExplicit(t *testing.T) {
	t.Run("existing file returns the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("token: \"x\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveConfigPath(path)
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != path {
			t.Errorf("expected %q, got %q", path, got)
		}
	})

	t.Run("missing file is an error naming the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		got, err := ResolveConfigPath(path)
		if err == nil {
			t.Fatalf("expected an error for missing explicit path %q, got path %q and nil error", path, got)
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error should contain the path %q, got: %v", path, err)
		}
	})

	t.Run("directory is an error naming the path", func(t *testing.T) {
		dir := t.TempDir()
		got, err := ResolveConfigPath(dir)
		if err == nil {
			t.Fatalf("expected an error for a directory path, got path %q and nil error", got)
		}
		if !strings.Contains(err.Error(), dir) {
			t.Errorf("error should contain the path %q, got: %v", dir, err)
		}
	})
}

func TestResolveConfigPathEnv(t *testing.T) {
	t.Run("existing file returns the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("token: \"x\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERMES_BROWSER_CONFIG", path)
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != path {
			t.Errorf("expected %q, got %q", path, got)
		}
	})

	t.Run("missing file is an error naming the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		t.Setenv("HERMES_BROWSER_CONFIG", path)
		got, err := ResolveConfigPath("")
		if err == nil {
			t.Fatalf("expected an error for missing env path %q, got path %q and nil error", path, got)
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error should contain the path %q, got: %v", path, err)
		}
	})
}

func TestResolveConfigPathFallbackLevels(t *testing.T) {
	// The explicit levels are empty in every subtest: neutralize the
	// environment so an inherited HERMES_BROWSER_CONFIG cannot pre-empt
	// the conventional locations, and keep each subtest in its own
	// working directory / HOME via t.TempDir.
	t.Setenv("HERMES_BROWSER_CONFIG", "")

	t.Run("current directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("token: \"cwd\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != "config.yaml" {
			t.Errorf("expected \"config.yaml\", got %q", got)
		}
	})

	t.Run("home directory", func(t *testing.T) {
		home := t.TempDir()
		cfgDir := filepath.Join(home, ".hermes-browser")
		if err := os.MkdirAll(cfgDir, 0755); err != nil {
			t.Fatal(err)
		}
		expected := filepath.Join(cfgDir, "config.yaml")
		if err := os.WriteFile(expected, []byte("token: \"home\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Chdir(t.TempDir()) // no config.yaml here
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != expected {
			t.Errorf("expected %q, got %q", expected, got)
		}
	})

	t.Run("nothing found returns empty string without error", func(t *testing.T) {
		// Fresh working directory and HOME, neither holding a config.yaml.
		t.Setenv("HOME", t.TempDir())
		t.Chdir(t.TempDir())
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("an absent conventional config file is not an error, got: %v", err)
		}
		if got != "" {
			t.Errorf("expected an empty path, got %q", got)
		}
	})
}

func TestLoadFromEmptyPath(t *testing.T) {
	t.Run("defaults with environment overrides and no file", func(t *testing.T) {
		// A fixed token keeps resolveTokens from generating
		// ~/.hermes-browser/.token; the cleared input_lease vars keep
		// inherited HB_INPUT_LEASE_* out of the assertion.
		t.Setenv("HB_TOKEN", "env-token")
		t.Setenv("HB_BROWSER_DEFAULT_TIMEOUT", "5000")
		clearInputLeaseEnv(t)

		cfg, err := LoadFrom("")
		if err != nil {
			t.Fatalf("expected the defaults to load, got: %v", err)
		}
		if cfg.Token != "env-token" {
			t.Errorf("expected the env token 'env-token', got '%s'", cfg.Token)
		}
		if cfg.Browser.DefaultTimeout != 5000 {
			t.Errorf("expected the env timeout 5000, got %d", cfg.Browser.DefaultTimeout)
		}
		if want := defaultInputLease; cfg.InputLease != want {
			t.Errorf("expected InputLease defaults %+v, got %+v", want, cfg.InputLease)
		}
		if cfg.WebSocket.ReadLimit != DefaultWSReadLimit {
			t.Errorf("expected ReadLimit default %d, got %d", DefaultWSReadLimit, cfg.WebSocket.ReadLimit)
		}
	})

	t.Run("invalid env mode still rejected", func(t *testing.T) {
		t.Setenv("HB_TOKEN", "env-token")
		clearInputLeaseEnv(t)
		t.Setenv("HB_INPUT_LEASE_MODE", "bogus")

		_, err := LoadFrom("")
		if err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Errorf("expected validation to reject the env mode, got: %v", err)
		}
	})
}

func TestLoadFromFile(t *testing.T) {
	t.Run("file values apply and missing keys keep defaults", func(t *testing.T) {
		// Neutralize ambient overrides so the file values are what the
		// assertions see ("" is treated as "not set").
		t.Setenv("HB_TOKEN", "")
		t.Setenv("HB_BROWSER_DEFAULT_TIMEOUT", "")
		clearInputLeaseEnv(t)

		path := filepath.Join(t.TempDir(), "config.yaml")
		content := []byte(`
token: "file-token"
input_lease:
  mode: strict
`)
		if err := os.WriteFile(path, content, 0644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadFrom(path)
		if err != nil {
			t.Fatalf("expected the file to load, got: %v", err)
		}
		if cfg.Token != "file-token" {
			t.Errorf("expected token 'file-token', got '%s'", cfg.Token)
		}
		if cfg.InputLease.Mode != "strict" {
			t.Errorf("expected the file's mode 'strict', got '%s'", cfg.InputLease.Mode)
		}
		// Fields the file does not mention keep their defaults.
		if want := leaseConfig(120, 600, 30, "strict"); cfg.InputLease != want {
			t.Errorf("expected InputLease %+v, got %+v", want, cfg.InputLease)
		}
		if cfg.Browser.DefaultTimeout != 30000 {
			t.Errorf("expected the default timeout 30000, got %d", cfg.Browser.DefaultTimeout)
		}
		if cfg.WebSocket.ReadLimit != DefaultWSReadLimit {
			t.Errorf("expected ReadLimit default %d, got %d", DefaultWSReadLimit, cfg.WebSocket.ReadLimit)
		}
	})

	t.Run("missing file is an error naming the path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		_, err := LoadFrom(path)
		if err == nil {
			t.Fatalf("expected an error loading missing file %q, got nil", path)
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error should contain the path %q, got: %v", path, err)
		}
	})
}

// TestResolveConfigPathPrecedence gives every level its own file and checks
// that each level wins over the ones below it. The home level is populated
// in every subtest; each subtest picks the working directory and the
// environment variable, so a returned path tells which level won.
func TestResolveConfigPathPrecedence(t *testing.T) {
	dir := t.TempDir()
	explicitPath := filepath.Join(dir, "explicit.yaml")
	envPath := filepath.Join(dir, "env.yaml")
	homeDir := filepath.Join(dir, "home")
	cwdDir := filepath.Join(dir, "cwd")
	emptyDir := filepath.Join(dir, "empty")
	for _, p := range []string{explicitPath, envPath, filepath.Join(homeDir, ".hermes-browser", "config.yaml"), filepath.Join(cwdDir, "config.yaml")} {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("token: \"x\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(emptyDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	t.Run("explicit wins over the environment variable", func(t *testing.T) {
		t.Setenv("HERMES_BROWSER_CONFIG", envPath)
		t.Chdir(emptyDir)
		got, err := ResolveConfigPath(explicitPath)
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != explicitPath {
			t.Errorf("expected %q, got %q", explicitPath, got)
		}
	})

	t.Run("environment variable wins over the current directory", func(t *testing.T) {
		t.Setenv("HERMES_BROWSER_CONFIG", envPath)
		t.Chdir(cwdDir)
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("expected no error, got: %v", err)
		}
		if got != envPath {
			t.Errorf("expected %q, got %q", envPath, got)
		}
	})

	t.Run("current directory wins over the home directory", func(t *testing.T) {
		// Set but empty: that counts as "not set", so the conventional
		// levels are searched and the empty value is never an error.
		t.Setenv("HERMES_BROWSER_CONFIG", "")
		t.Chdir(cwdDir)
		got, err := ResolveConfigPath("")
		if err != nil {
			t.Fatalf("an empty HERMES_BROWSER_CONFIG counts as unset, got: %v", err)
		}
		if got != "config.yaml" {
			t.Errorf("expected \"config.yaml\", got %q", got)
		}
	})
}

// TestResolveConfigPathSymlinks: the explicit check stats its path, which
// follows symbolic links, so a link is judged by what it points at.
func TestResolveConfigPathSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Symlink needs extra privileges on Windows")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "target.yaml")
	subdir := filepath.Join(dir, "subdir")
	if err := os.WriteFile(target, []byte("token: \"x\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(subdir, 0755); err != nil {
		t.Fatal(err)
	}
	toFile := filepath.Join(dir, "to-file.yaml")
	dangling := filepath.Join(dir, "dangling.yaml")
	toDir := filepath.Join(dir, "to-dir.yaml")
	for link, pointed := range map[string]string{toFile: target, dangling: filepath.Join(dir, "missing.yaml"), toDir: subdir} {
		if err := os.Symlink(pointed, link); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("link to a regular file is accepted", func(t *testing.T) {
		got, err := ResolveConfigPath(toFile)
		if err != nil {
			t.Fatalf("expected the link to be followed, got: %v", err)
		}
		if got != toFile {
			t.Errorf("expected %q, got %q", toFile, got)
		}
	})

	t.Run("dangling link is reported as missing", func(t *testing.T) {
		_, err := ResolveConfigPath(dangling)
		if err == nil || !strings.Contains(err.Error(), "config file not found: "+dangling) {
			t.Errorf("expected a not-found error naming %q, got: %v", dangling, err)
		}
	})

	t.Run("link to a directory is not a regular file", func(t *testing.T) {
		_, err := ResolveConfigPath(toDir)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), toDir) {
			t.Errorf("expected a not-a-regular-file error naming %q, got: %v", toDir, err)
		}
	})

	t.Run("the environment variable level follows the same rules", func(t *testing.T) {
		t.Setenv("HERMES_BROWSER_CONFIG", dangling)
		_, err := ResolveConfigPath("")
		if err == nil || !strings.Contains(err.Error(), "config file not found: "+dangling) {
			t.Errorf("expected a not-found error naming %q, got: %v", dangling, err)
		}
	})
}

// TestLoadFromFileErrors pins the two error wrappings of LoadFrom: the
// message names the operation and the path, and the cause stays unwrappable.
func TestLoadFromFileErrors(t *testing.T) {
	t.Run("a path that cannot be read", func(t *testing.T) {
		dir := t.TempDir() // a directory: ReadFile fails on it on every platform
		_, err := LoadFrom(dir)
		if err == nil || !strings.Contains(err.Error(), "reading config file "+dir) {
			t.Fatalf("expected a reading error naming %q, got: %v", dir, err)
		}
		if errors.Unwrap(err) == nil {
			t.Errorf("the cause should be wrapped with %%w, got: %v", err)
		}
	})

	t.Run("a file that is not valid YAML", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "broken.yaml")
		if err := os.WriteFile(path, []byte("token: [unclosed\n"), 0644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadFrom(path)
		if err == nil || !strings.Contains(err.Error(), "parsing config file "+path) {
			t.Fatalf("expected a parsing error naming %q, got: %v", path, err)
		}
		if errors.Unwrap(err) == nil {
			t.Errorf("the cause should be wrapped with %%w, got: %v", err)
		}
	})
}

// TestLoadFromEnvOverridesFile pins the order inside LoadFrom when a file
// and the environment both set a field: the environment wins, the fields
// only the file sets survive, and a read_limit from the file is kept (only
// 0 is replaced by the default).
func TestLoadFromEnvOverridesFile(t *testing.T) {
	t.Setenv("HB_TOKEN", "env-token")
	t.Setenv("HB_BROWSER_DEFAULT_TIMEOUT", "5000")
	clearInputLeaseEnv(t)
	t.Setenv("HB_INPUT_LEASE_MAX_WAIT_S", "7")

	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`token: "file-token"
websocket:
  read_limit: 1024
browser:
  default_timeout: 1000
input_lease:
  default_ttl_s: 90
  max_wait_s: 20
  mode: advisory
`)
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("expected the file to load, got: %v", err)
	}
	if cfg.Token != "env-token" || cfg.GetHTTPToken() != "env-token" || cfg.GetWebSocketToken() != "env-token" {
		t.Errorf("expected the env token on every token field, got token %q, http %q, ws %q",
			cfg.Token, cfg.GetHTTPToken(), cfg.GetWebSocketToken())
	}
	if cfg.Browser.DefaultTimeout != 5000 {
		t.Errorf("expected the env timeout 5000 to beat the file's 1000, got %d", cfg.Browser.DefaultTimeout)
	}
	if want := leaseConfig(90, 600, 7, "advisory"); cfg.InputLease != want {
		t.Errorf("expected InputLease %+v (the environment sets one field, the file the rest), got %+v", want, cfg.InputLease)
	}
	if cfg.WebSocket.ReadLimit != 1024 {
		t.Errorf("expected the file's read_limit 1024 to be kept, got %d", cfg.WebSocket.ReadLimit)
	}
}

// TestLoadFromRepeatable: LoadFrom keeps no state between calls — no flag
// registration, no shared Config — so one process can load config files
// again and again. (Load() cannot: it re-registers the -c flag and panics
// on a second call.) This is what lets P1-8's CLI load its own config, and
// what makes every LoadFrom test in this file possible.
func TestLoadFromRepeatable(t *testing.T) {
	// "" is "not set": the file tokens stay visible.
	t.Setenv("HB_TOKEN", "")
	clearInputLeaseEnv(t)

	write := func(yamlText string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(yamlText), 0644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	first := write("token: \"first-token\"\nbrowser:\n  default_timeout: 1000\n")
	second := write("token: \"second-token\"\nbrowser:\n  default_timeout: 2000\n")

	load := func(label, path, token string, timeout int) *Config {
		t.Helper()
		cfg, err := LoadFrom(path)
		if err != nil {
			t.Fatalf("%s: expected no error, got: %v", label, err)
		}
		if cfg.Token != token || cfg.Browser.DefaultTimeout != timeout {
			t.Errorf("%s: expected token %q and timeout %d, got %q and %d",
				label, token, timeout, cfg.Token, cfg.Browser.DefaultTimeout)
		}
		// Tokens are resolved on every call, from that call's values.
		if cfg.GetHTTPToken() != token || cfg.GetWebSocketToken() != token {
			t.Errorf("%s: expected resolved tokens %q, got http %q and ws %q",
				label, token, cfg.GetHTTPToken(), cfg.GetWebSocketToken())
		}
		return cfg
	}

	cfg1 := load("first file", first, "first-token", 1000)
	cfg2 := load("second file", second, "second-token", 2000)
	load("first file again", first, "first-token", 1000)

	if cfg1 == cfg2 {
		t.Error("each call must return its own Config")
	}
	// Earlier results are not rewritten by later calls.
	if cfg1.Token != "first-token" || cfg1.Browser.DefaultTimeout != 1000 || cfg1.GetHTTPToken() != "first-token" {
		t.Errorf("the first result changed after later loads: token %q, timeout %d, http token %q",
			cfg1.Token, cfg1.Browser.DefaultTimeout, cfg1.GetHTTPToken())
	}
}

// TestLoadWiring pins the wiring of Load() itself — flag or environment →
// ResolveConfigPath → LoadFrom — by running the real Load() in a child test
// process. Load() registers -c on flag.CommandLine and panics on a second
// registration, so it can run once per process at most; the one call this
// process can make is taken by TestLoadLegacyConfigWithoutInputLease, whose
// assertions are all satisfiable from the defaults plus the environment
// alone. The child gets a fresh flag set, a throwaway HOME and working
// directory, and — for the flag route — rewritten os.Args, because go
// test's own flag parsing rejects an unknown -c before any test runs.
func TestLoadWiring(t *testing.T) {
	if out := os.Getenv("HERMES_BROWSER_TEST_LOAD_OUT"); out != "" {
		// Child process: exactly one Load() call, its outcome written to out.
		if c := os.Getenv("HERMES_BROWSER_TEST_LOAD_C"); c != "" {
			os.Args = []string{os.Args[0], "-c", c}
		}
		var result string
		if cfg, err := Load(); err != nil {
			result = "error: " + err.Error()
		} else {
			result = fmt.Sprintf("token=%s timeout=%d http=%s ws=%s", cfg.Token, cfg.Browser.DefaultTimeout, cfg.GetHTTPToken(), cfg.GetWebSocketToken())
		}
		if err := os.WriteFile(out, []byte(result), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}

	exe, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	workDir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("token: \"file-token\"\nbrowser:\n  default_timeout: 1234\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// The child's environment is built from scratch: nothing inherited
	// (no HB_*, no HERMES_BROWSER_CONFIG) and a HOME nothing else uses, so
	// the token a default load generates never lands in the real one.
	baseEnv := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	for _, k := range inputLeaseEnvVars {
		baseEnv = append(baseEnv, k+"=")
	}

	// load runs Load() once in a child with the given extra environment and
	// returns what the child observed.
	load := func(t *testing.T, extra ...string) string {
		t.Helper()
		out := filepath.Join(t.TempDir(), "result")
		cmd := exec.Command(exe, "-test.run=^TestLoadWiring$")
		cmd.Dir = workDir
		cmd.Env = append(append([]string{}, baseEnv...), extra...)
		cmd.Env = append(cmd.Env, "HERMES_BROWSER_TEST_LOAD_OUT="+out)
		combined, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the child's Load() run failed: %v\n%s", err, combined)
		}
		result, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("the child wrote no result (%v):\n%s", err, combined)
		}
		return string(result)
	}

	const want = "token=file-token timeout=1234 http=file-token ws=file-token"

	t.Run("-c flag", func(t *testing.T) {
		if got := load(t, "HERMES_BROWSER_CONFIG=", "HERMES_BROWSER_TEST_LOAD_C="+configPath); got != want {
			t.Errorf("expected %q, got %q", want, got)
		}
	})

	t.Run("HERMES_BROWSER_CONFIG", func(t *testing.T) {
		if got := load(t, "HERMES_BROWSER_CONFIG="+configPath); got != want {
			t.Errorf("expected %q, got %q", want, got)
		}
	})

	t.Run("-c pointing at a missing file is an error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.yaml")
		if got, want := load(t, "HERMES_BROWSER_CONFIG=", "HERMES_BROWSER_TEST_LOAD_C="+missing),
			"error: config file not found: "+missing; got != want {
			t.Errorf("expected %q, got %q", want, got)
		}
	})

	t.Run("no file anywhere loads the defaults and generates a token", func(t *testing.T) {
		fields := strings.Fields(load(t, "HERMES_BROWSER_CONFIG="))
		if len(fields) != 4 || fields[0] != "token=" || fields[1] != "timeout=30000" {
			t.Fatalf("expected 'token= timeout=30000 http=… ws=…' (no configured token, default timeout), got %q", fields)
		}
		// The top-level token stays empty; each transport gets the same
		// generated token (32 random bytes as hex).
		token := strings.TrimPrefix(fields[2], "http=")
		if len(token) != 64 || fields[3] != "ws="+token {
			t.Errorf("expected one generated 64-hex-character token on both transports, got %q", fields)
		}
	})
}
