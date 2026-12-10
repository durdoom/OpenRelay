// Package config loads server configuration: built-in defaults, then an
// optional YAML file, then OR_* environment variables (file < env).
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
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
}

// Defaults returns the built-in development configuration.
func Defaults() Config {
	return Config{
		ListenAddr: ":8080",
		DataDir:    "./data",
		LogLevel:   "info",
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
	set("OR_LISTEN_ADDR", &c.ListenAddr)
	set("OR_DATA_DIR", &c.DataDir)
	set("OR_LOG_LEVEL", &c.LogLevel)
	set("OR_LOG_FILE", &c.LogFile)
}

// Validate checks the configuration for internal consistency.
func (c Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
		return fmt.Errorf("listen_addr %q: %w", c.ListenAddr, err)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log_level %q must be debug|info|warn|error", c.LogLevel)
	}
	if c.DataDir == "" {
		return errors.New("data_dir must not be empty")
	}
	return nil
}
