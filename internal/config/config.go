// Package config loads server configuration: built-in defaults, then an
// optional YAML file, then OR_* environment variables (file < env).
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the server configuration.
type Config struct {
	// ListenAddr is the main HTTP/WS listener ("host:port").
	ListenAddr string `yaml:"listen_addr"`
	// DataDir holds the SQLite state file and other server artifacts.
	DataDir string `yaml:"data_dir"`
	// LogLevel is one of debug, info, warn, error.
	LogLevel string `yaml:"log_level"`
	// LogFile, when set, additionally receives rotated JSON logs.
	LogFile string `yaml:"log_file"`
	// Domain enables TLS mode (ADR-007): the main listener serves
	// certificates via Let's Encrypt autocert; empty keeps plain HTTP.
	// A comma-separated list whitelists several names.
	Domain string `yaml:"domain"`
	// HTTPAddr is the ACME challenge + redirect listener (TLS mode only).
	HTTPAddr string `yaml:"http_addr"`
	// ACMECacheDir stores autocert certificates; empty means
	// <data_dir>/acme.
	ACMECacheDir string `yaml:"acme_cache_dir"`
	// WSRatePerMin bounds /ws requests per remote IP per minute
	// (burst in WSBurst); 0 disables the limiter.
	WSRatePerMin int `yaml:"ws_rate_per_min"`
	// WSBurst is the token-bucket burst depth for /ws requests.
	WSBurst int `yaml:"ws_rate_burst"`
	// AdminAddr enables the admin plane (ADR-008) on this listener;
	// empty (default) keeps it disabled. Use a loopback address unless
	// the LAN is trusted.
	AdminAddr string `yaml:"admin_addr"`
}

// Defaults returns the built-in development configuration.
func Defaults() Config {
	return Config{
		ListenAddr:   ":8080",
		DataDir:      "./data",
		LogLevel:     "info",
		HTTPAddr:     ":80",
		WSRatePerMin: 30,
		WSBurst:      20,
	}
}

// Load builds the configuration: defaults, then the YAML file at path
// (a missing file is not an error), then OR_* environment variables.
func Load(path string) (Config, error) {
	cfg := Defaults()
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return cfg, fmt.Errorf("parse config %s: %w", path, err)
			}
		case errors.Is(err, os.ErrNotExist):
			// No file: defaults + env only.
		default:
			return cfg, fmt.Errorf("read config %s: %w", path, err)
		}
	}
	applyEnv(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func applyEnv(c *Config) {
	set := func(key string, dst *string) {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			*dst = v
		}
	}
	setInt := func(key string, dst *int) {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	set("OR_LISTEN_ADDR", &c.ListenAddr)
	set("OR_DATA_DIR", &c.DataDir)
	set("OR_LOG_LEVEL", &c.LogLevel)
	set("OR_LOG_FILE", &c.LogFile)
	set("OR_DOMAIN", &c.Domain)
	set("OR_HTTP_ADDR", &c.HTTPAddr)
	set("OR_ACME_CACHE_DIR", &c.ACMECacheDir)
	set("OR_ADMIN_ADDR", &c.AdminAddr)
	setInt("OR_WS_RATE_PER_MIN", &c.WSRatePerMin)
	setInt("OR_WS_RATE_BURST", &c.WSBurst)
}

// Validate checks the configuration for internal consistency.
func (c Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
		return fmt.Errorf("listen_addr %q: %w", c.ListenAddr, err)
	}
	if _, _, err := net.SplitHostPort(c.HTTPAddr); err != nil {
		return fmt.Errorf("http_addr %q: %w", c.HTTPAddr, err)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level %q must be debug|info|warn|error", c.LogLevel)
	}
	if c.DataDir == "" {
		return errors.New("data_dir must not be empty")
	}
	if c.WSRatePerMin < 0 || c.WSBurst < 0 {
		return errors.New("ws_rate_per_min and ws_rate_burst must be >= 0 (0 disables)")
	}
	if c.WSBurst > 0 && c.WSRatePerMin == 0 {
		return errors.New("ws_rate_burst without ws_rate_per_min makes no sense")
	}
	if c.AdminAddr != "" {
		if _, _, err := net.SplitHostPort(c.AdminAddr); err != nil {
			return fmt.Errorf("admin_addr %q: %w", c.AdminAddr, err)
		}
	}
	return nil
}
