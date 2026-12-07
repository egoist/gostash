package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"none", 0},
		{"unlimited", 0},
		{"512", 512},
		{"10 KiB", 10 * 1024},
		{"500MiB", 500 * 1024 * 1024},
		{"20 GiB", 20 * 1024 * 1024 * 1024},
		{"1.5 GiB", int64(1.5 * 1024 * 1024 * 1024)},
		{"10GB", 10_000_000_000},
	}
	for _, tc := range cases {
		got, err := ParseSize(tc.in)
		if err != nil {
			t.Fatalf("ParseSize(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if _, err := ParseSize("bogus"); err == nil {
		t.Error("expected error for bogus size")
	}
}

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"0", 0},
		{"none", 0},
		{"30m", 30 * time.Minute},
		{"1h", time.Hour},
		{"1 hour", time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"7 days", 7 * 24 * time.Hour},
		{"2 weeks", 14 * 24 * time.Hour},
	}
	for _, tc := range cases {
		got, err := ParseDuration(tc.in)
		if err != nil {
			t.Fatalf("ParseDuration(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseDuration(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestLoadFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	content := `
# Comment
dir = "` + filepath.Join(dir, "cache") + `"
max-size = "15 GiB"
max-unused = "3 days"

[gc]
frequency = "30 minutes"
enabled = false
min-free-percent = 10
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSTASH_CONFIG", cfgPath)
	t.Setenv("GOSTASH_GC_ENABLED", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Dir != filepath.Join(dir, "cache") {
		t.Errorf("Dir = %q", cfg.Dir)
	}
	if cfg.MaxSize != 15*1024*1024*1024 {
		t.Errorf("MaxSize = %d", cfg.MaxSize)
	}
	if cfg.MaxUnused != 3*24*time.Hour {
		t.Errorf("MaxUnused = %v", cfg.MaxUnused)
	}
	if cfg.GCFrequency != 30*time.Minute {
		t.Errorf("GCFrequency = %v", cfg.GCFrequency)
	}
	if !cfg.GCEnabled {
		t.Errorf("GCEnabled should be overridden to true by env")
	}
	if cfg.MinFreePercent != 10 {
		t.Errorf("MinFreePercent = %d", cfg.MinFreePercent)
	}
}
