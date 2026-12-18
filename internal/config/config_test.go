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
// Load() finds its file through -c or HERMES_BROWSER_CONFIG, and
// findConfigPath re-registers the -c flag on every call, so Load() may be
// called at most once per test process. This is that one call; P1-7 splits
// out LoadFrom to lift the restriction.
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
