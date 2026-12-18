package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the top-level configuration structure.
type Config struct {
	Token      string           `yaml:"token"`
	Server     ServerConfig     `yaml:"server"`
	WebSocket  WSConfig         `yaml:"websocket"`
	Browser    BrowserConfig    `yaml:"browser"`
	Logging    LoggingConfig    `yaml:"logging"`
	InputLease InputLeaseConfig `yaml:"input_lease"`
}

// ServerConfig holds MCP HTTP transport settings.
type ServerConfig struct {
	HTTP HTTPConfig `yaml:"http"`
}

// HTTPConfig holds HTTP transport bind address and optional token override.
type HTTPConfig struct {
	Bind  string `yaml:"bind"`
	Token string `yaml:"token"`
}

// WSConfig holds WebSocket server settings.
type WSConfig struct {
	Bind              string   `yaml:"bind"`
	Token             string   `yaml:"token"`
	AllowedExtensions []string `yaml:"allowed_extensions"`
	// ReadLimit is the max size in bytes of a single WebSocket message
	// received from the Extension. Screenshots are returned as base64
	// images (multi-MB), so this must be far above the library default
	// of 32KB.
	ReadLimit int64 `yaml:"read_limit"`
}

// DefaultWSReadLimit allows ~64MB messages (base64 screenshots are large).
const DefaultWSReadLimit = 64 << 20

// BrowserConfig holds default browser operation settings.
type BrowserConfig struct {
	DefaultTimeout    int    `yaml:"default_timeout"`
	DefaultWaitUntil  string `yaml:"default_wait_until"`
	ScreenshotFormat  string `yaml:"screenshot_format"`
	ScreenshotQuality int    `yaml:"screenshot_quality"`
	MaxContentLength  int    `yaml:"max_content_length"`
}

// LoggingConfig holds logging settings.
type LoggingConfig struct {
	Level string `yaml:"level"`
	File  string `yaml:"file"`
}

// InputLeaseConfig holds the input lease settings
// (docs/PLAN-INPUT-LEASE.md §3.4). The lease serializes foreground
// input between drivers; Mode picks the enforcement behavior (§3.6).
type InputLeaseConfig struct {
	// DefaultTTLSecs is the lease duration in seconds used when a
	// request does not specify ttl_s.
	DefaultTTLSecs int `yaml:"default_ttl_s"`
	// MaxTTLSecs is the upper clamp for a requested ttl_s.
	MaxTTLSecs int `yaml:"max_ttl_s"`
	// MaxWaitSecs is the server-side cap on a single blocking wait.
	// The default of 30 is the landing point of invariant I7: MCP
	// clients time out single tool calls well below a longer block,
	// which would surface as a connection error instead of LEASE_HELD.
	// Longer waits belong in the driver's client-side loop (§3.5).
	MaxWaitSecs int `yaml:"max_wait_s"`
	// Mode is the enforcement mode: off (default), advisory or strict.
	Mode string `yaml:"mode"`
}

// tokenDir is the directory for token persistence.
const tokenDir = "~/.hermes-browser"

// tokenFile is the token file name.
const tokenFile = ".token"

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Browser: BrowserConfig{
			DefaultTimeout:    30000,
			DefaultWaitUntil:  "networkidle",
			ScreenshotFormat:  "jpeg",
			ScreenshotQuality: 80,
			MaxContentLength:  500000,
		},
		Logging: LoggingConfig{
			Level: "info",
		},
		InputLease: InputLeaseConfig{
			DefaultTTLSecs: 120,
			MaxTTLSecs:     600,
			// 30s is invariant I7's landing point: the server must not
			// block a single call longer than common MCP client timeouts
			// (docs/PLAN-INPUT-LEASE.md §3.5).
			MaxWaitSecs: 30,
			Mode:        "off",
		},
	}
}

// Load loads configuration with the following priority (high to low):
// 1. Command line flag -c
// 2. Environment variable HERMES_BROWSER_CONFIG
// 3. ./config.yaml
// 4. ~/.hermes-browser/config.yaml
// 5. Executable directory config.yaml (not implemented for simplicity)
//
// An explicitly requested config file (-c or HERMES_BROWSER_CONFIG) that
// does not exist is an error, not a silent fall back to the defaults: a
// typo in the path must fail loudly at startup (P1-7). The automatic
// levels keep the old "absent means use the defaults" behavior.
func Load() (*Config, error) {
	var configFlag string
	flag.StringVar(&configFlag, "c", "", "path to config file")
	flag.Parse()

	configPath, err := ResolveConfigPath(configFlag)
	if err != nil {
		return nil, err
	}
	return LoadFrom(configPath)
}

// ResolveConfigPath resolves which config file to load, without parsing
// the command line. Priority (high to low):
// 1. explicit (a caller-provided path, e.g. the -c flag value)
// 2. Environment variable HERMES_BROWSER_CONFIG
// 3. ./config.yaml
// 4. ~/.hermes-browser/config.yaml
//
// The first two levels are explicit requests: when they name a path that
// does not exist (or is not a regular file), ResolveConfigPath returns an
// error instead of silently continuing without a config file. The last
// two levels are conventional locations: when nothing is found there the
// return value is the empty string, meaning "no config file, use the
// defaults" — that is not an error.
func ResolveConfigPath(explicit string) (string, error) {
	// 1. Explicit path (the -c flag value or a caller-supplied path)
	if explicit != "" {
		if err := checkExplicitConfigFile(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}

	// 2. Environment variable
	envPath := os.Getenv("HERMES_BROWSER_CONFIG")
	if envPath != "" {
		if err := checkExplicitConfigFile(envPath); err != nil {
			return "", err
		}
		return envPath, nil
	}

	// 3. Current directory
	if _, err := os.Stat("config.yaml"); err == nil {
		return "config.yaml", nil
	}

	// 4. ~/.hermes-browser/config.yaml
	homeDir, err := os.UserHomeDir()
	if err == nil {
		path := filepath.Join(homeDir, ".hermes-browser", "config.yaml")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}

	return "", nil
}

// checkExplicitConfigFile verifies that an explicitly requested config
// path exists and is a regular file. Anything else is an error: explicit
// configuration must never be silently ignored (P1-7).
func checkExplicitConfigFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("config file not found: %s", path)
		}
		return fmt.Errorf("checking config file %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("config path is not a regular file: %s", path)
	}
	return nil
}

// LoadFrom loads configuration from the file at path, without parsing the
// command line. An empty path means "no config file": the defaults are
// used and the environment overrides and validation still apply. Callers
// that need command-line support use Load; callers with their own flag
// handling (e.g. subcommands) resolve the path themselves with
// ResolveConfigPath and hand it here.
func LoadFrom(path string) (*Config, error) {
	cfg := DefaultConfig()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading config file %s: %w", path, err)
		}
		// yaml.Unmarshal fills in only the keys present in the file: a
		// config written before input_lease existed, or one that lists
		// only some of its fields, keeps the DefaultConfig values and so
		// still passes validateInputLease below.
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing config file %s: %w", path, err)
		}
	}

	// Environment overrides first, then validation of the final values
	// (applyEnvOverridesAndValidate keeps that order in one place).
	if err := cfg.applyEnvOverridesAndValidate(); err != nil {
		return nil, err
	}

	// WebSocket read limit: 0 means "not configured" — apply default.
	if cfg.WebSocket.ReadLimit == 0 {
		cfg.WebSocket.ReadLimit = DefaultWSReadLimit
	}

	// Resolve tokens
	if err := cfg.resolveTokens(); err != nil {
		return nil, fmt.Errorf("resolving tokens: %w", err)
	}

	return cfg, nil
}

// applyEnvOverrides overrides config fields from environment variables (HB_ prefix).
func (c *Config) applyEnvOverrides() {
	if v := os.Getenv("HB_TOKEN"); v != "" {
		c.Token = v
	}
	if v := os.Getenv("HB_SERVER_HTTP_BIND"); v != "" {
		c.Server.HTTP.Bind = v
	}
	if v := os.Getenv("HB_SERVER_HTTP_TOKEN"); v != "" {
		c.Server.HTTP.Token = v
	}
	if v := os.Getenv("HB_WEBSOCKET_BIND"); v != "" {
		c.WebSocket.Bind = v
	}
	if v := os.Getenv("HB_WEBSOCKET_TOKEN"); v != "" {
		c.WebSocket.Token = v
	}
	if v := os.Getenv("HB_BROWSER_DEFAULT_WAIT_UNTIL"); v != "" {
		c.Browser.DefaultWaitUntil = v
	}
	if v := os.Getenv("HB_BROWSER_DEFAULT_TIMEOUT"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			c.Browser.DefaultTimeout = i
		}
	}
	if v := os.Getenv("HB_LOGGING_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := os.Getenv("HB_INPUT_LEASE_DEFAULT_TTL_S"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			c.InputLease.DefaultTTLSecs = i
		}
	}
	if v := os.Getenv("HB_INPUT_LEASE_MAX_TTL_S"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			c.InputLease.MaxTTLSecs = i
		}
	}
	if v := os.Getenv("HB_INPUT_LEASE_MAX_WAIT_S"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			c.InputLease.MaxWaitSecs = i
		}
	}
	if v := os.Getenv("HB_INPUT_LEASE_MODE"); v != "" {
		c.InputLease.Mode = v
	}
}

// applyEnvOverridesAndValidate applies the HB_* environment overrides and
// then validates the result. The order matters: validation must see the
// values the process will actually run with, so an invalid value supplied
// through the environment is rejected exactly like one from the file.
func (c *Config) applyEnvOverridesAndValidate() error {
	c.applyEnvOverrides()
	return c.validateInputLease()
}

// validateInputLease checks the input_lease settings. It runs after the
// environment overrides (see applyEnvOverridesAndValidate) so that invalid
// env-provided values are rejected as well.
func (c *Config) validateInputLease() error {
	l := &c.InputLease
	switch l.Mode {
	case "off", "advisory", "strict":
	default:
		return fmt.Errorf("input_lease.mode must be one of off, advisory, strict, got %q", l.Mode)
	}
	if l.DefaultTTLSecs <= 0 {
		return fmt.Errorf("input_lease.default_ttl_s must be positive, got %d", l.DefaultTTLSecs)
	}
	if l.MaxTTLSecs <= 0 {
		return fmt.Errorf("input_lease.max_ttl_s must be positive, got %d", l.MaxTTLSecs)
	}
	if l.MaxWaitSecs <= 0 {
		return fmt.Errorf("input_lease.max_wait_s must be positive, got %d", l.MaxWaitSecs)
	}
	return nil
}

// resolveTokens ensures tokens are properly set, auto-generating if needed.
func (c *Config) resolveTokens() error {
	// Resolve HTTP token
	if c.Server.HTTP.Token == "" {
		c.Server.HTTP.Token = c.Token
	}
	if c.Server.HTTP.Token == "" {
		token, err := loadOrGenerateToken()
		if err != nil {
			return err
		}
		c.Server.HTTP.Token = token
	}

	// Resolve WebSocket token
	if c.WebSocket.Token == "" {
		c.WebSocket.Token = c.Token
	}
	if c.WebSocket.Token == "" {
		token, err := loadOrGenerateToken()
		if err != nil {
			return err
		}
		c.WebSocket.Token = token
	}

	return nil
}

// loadOrGenerateToken loads the token from the persistent file,
// or generates a new one if the file doesn't exist.
func loadOrGenerateToken() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("getting home directory: %w", err)
	}

	dir := filepath.Join(homeDir, ".hermes-browser")
	tokenPath := filepath.Join(dir, tokenFile)

	// Try to read existing token
	data, err := os.ReadFile(tokenPath)
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}

	// Generate new token
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("reading token file: %w", err)
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("generating token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)

	// Persist token
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("creating token directory: %w", err)
	}
	if err := os.WriteFile(tokenPath, []byte(token+"\n"), 0600); err != nil {
		return "", fmt.Errorf("writing token file: %w", err)
	}

	fmt.Fprintf(os.Stderr, "Token auto-generated and saved to %s\n", tokenPath)
	return token, nil
}

// GetHTTPToken returns the effective token for HTTP transport.
func (c *Config) GetHTTPToken() string {
	return c.Server.HTTP.Token
}

// GetWebSocketToken returns the effective token for WebSocket transport.
func (c *Config) GetWebSocketToken() string {
	return c.WebSocket.Token
}

// IsStdinPipe checks if stdin is a pipe (not a terminal).
func IsStdinPipe() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice == 0
}
