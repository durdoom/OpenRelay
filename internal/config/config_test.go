package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultsAreValid(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load defaults: %v", err)
	}
	if cfg.ListenAddr != ":8080" || cfg.DataDir != "./data" || cfg.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestMissingFileUsesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("expected default log level, got %q", cfg.LogLevel)
	}
}

func TestFileThenEnvPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "openrelay.yaml")
	content := "listen_addr: :9000\nlog_level: warn\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":9000" || cfg.LogLevel != "warn" {
		t.Fatalf("file values not applied: %+v", cfg)
	}

	t.Setenv("OR_LOG_LEVEL", "debug")
	t.Setenv("OR_DATA_DIR", "D:/tmp/or-data")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("load with env: %v", err)
	}
	if cfg.LogLevel != "debug" || cfg.DataDir != "D:/tmp/or-data" {
		t.Fatalf("env must override file: %+v", cfg)
	}
	if cfg.ListenAddr != ":9000" {
		t.Fatalf("file values must survive when no env override exists: %+v", cfg)
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	cases := []Config{
		{ListenAddr: "no-port", DataDir: "d", LogLevel: "info"},
		{ListenAddr: ":8080", DataDir: "d", LogLevel: "loud"},
		{ListenAddr: ":8080", DataDir: "", LogLevel: "info"},
	}
	for i, c := range cases {
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d: expected error for %+v", i, c)
		}
	}
}
