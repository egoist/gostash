package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultMaxSize        int64         = 20 * 1024 * 1024 * 1024 // 20 GiB
	DefaultMaxUnused      time.Duration = 7 * 24 * time.Hour      // 7 days
	DefaultGCFrequency    time.Duration = 1 * time.Hour           // 1 hour
	DefaultGraceWindow    time.Duration = 1 * time.Hour           // 1 hour
	DefaultEmergencyGrace time.Duration = 10 * time.Minute        // 10 minutes
	DefaultMinFreePercent               = 5                       // 5% of disk
	DefaultMaxMinFree     int64         = 20 * 1024 * 1024 * 1024 // capped at 20 GiB
)

// Config holds all runtime settings for gostash.
type Config struct {
	// Dir is the root directory where cached artifacts are stored.
	Dir string
	// MaxSize is the maximum total size of the cache in bytes. 0 means unlimited.
	MaxSize int64
	// MaxUnused evicts entries not accessed for this duration. 0 means no age limit.
	MaxUnused time.Duration
	// GCFrequency is the minimum interval between automatic GC passes. 0 means always, <0 means never.
	GCFrequency time.Duration
	// GraceWindow protects recently touched files from normal GC so active builds are never disrupted.
	GraceWindow time.Duration
	// EmergencyGrace protects files from disk-pressure GC.
	EmergencyGrace time.Duration
	// MinFreePercent triggers disk-pressure eviction when free space drops below this percentage (capped at MaxMinFree).
	MinFreePercent int
	// MaxMinFree caps the minimum free space threshold in bytes.
	MaxMinFree int64
	// GCEnabled toggles automatic background GC on close.
	GCEnabled bool
	// ModMaxUnused optionally prunes unused module versions in GOMODCACHE (0 = disabled).
	ModMaxUnused time.Duration
}

// DefaultCacheDir returns the default directory for gostash's build cache.
func DefaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("resolve cache dir: %w", err)
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "gostash"), nil
}

// DefaultConfigDir returns the directory for gostash's config and install state.
func DefaultConfigDir() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "gostash"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve config dir: %w", err)
	}
	return filepath.Join(home, ".config", "gostash"), nil
}

// ConfigFilePath returns the path to gostash's config file.
func ConfigFilePath() (string, error) {
	if p := os.Getenv("GOSTASH_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.toml"), nil
}

// Default returns zero-config defaults.
func Default() (*Config, error) {
	dir, err := DefaultCacheDir()
	if err != nil {
		return nil, err
	}
	return &Config{
		Dir:            dir,
		MaxSize:        DefaultMaxSize,
		MaxUnused:      DefaultMaxUnused,
		GCFrequency:    DefaultGCFrequency,
		GraceWindow:    DefaultGraceWindow,
		EmergencyGrace: DefaultEmergencyGrace,
		MinFreePercent: DefaultMinFreePercent,
		MaxMinFree:     DefaultMaxMinFree,
		GCEnabled:      true,
		ModMaxUnused:   0,
	}, nil
}

// Load reads defaults, overlays config.toml if present, and overlays GOSTASH_* env vars.
func Load() (*Config, error) {
	cfg, err := Default()
	if err != nil {
		return nil, err
	}

	if path, err := ConfigFilePath(); err == nil {
		if err := cfg.loadFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("load %s: %w", path, err)
		}
	}

	if err := cfg.applyEnv(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) loadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	section := ""
	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(stripComment(scanner.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("line %d: expected key = value", lineNo)
		}
		key := strings.TrimSpace(k)
		if section != "" {
			key = section + "." + key
		}
		val := unquote(strings.TrimSpace(v))
		if err := c.setKey(key, val); err != nil {
			return fmt.Errorf("line %d (%s): %w", lineNo, key, err)
		}
	}
	return scanner.Err()
}

func (c *Config) applyEnv() error {
	envs := []struct {
		env string
		key string
	}{
		{"GOSTASH_DIR", "dir"},
		{"GOSTASH_MAX_SIZE", "max_size"},
		{"GOSTASH_MAX_UNUSED", "max_unused"},
		{"GOSTASH_GC_FREQUENCY", "gc_frequency"},
		{"GOSTASH_GC_ENABLED", "gc_enabled"},
		{"GOSTASH_MIN_FREE_PERCENT", "min_free_percent"},
		{"GOSTASH_MOD_MAX_UNUSED", "mod_max_unused"},
	}
	for _, e := range envs {
		if v, ok := os.LookupEnv(e.env); ok && strings.TrimSpace(v) != "" {
			if err := c.setKey(e.key, strings.TrimSpace(v)); err != nil {
				return fmt.Errorf("%s: %w", e.env, err)
			}
		}
	}
	return nil
}

func (c *Config) setKey(key, val string) error {
	// Normalize hyphenated keys and optional [gc] section prefix.
	norm := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	norm = strings.TrimPrefix(norm, "gc.")
	switch norm {
	case "dir", "cache_dir":
		expanded, err := expandHome(val)
		if err != nil {
			return err
		}
		c.Dir = expanded
	case "max_size":
		sz, err := ParseSize(val)
		if err != nil {
			return err
		}
		c.MaxSize = sz
	case "max_unused":
		d, err := ParseDuration(val)
		if err != nil {
			return err
		}
		c.MaxUnused = d
	case "frequency", "gc_frequency":
		switch strings.ToLower(val) {
		case "always":
			c.GCFrequency = 0
		case "never":
			c.GCFrequency = -1
		default:
			d, err := ParseDuration(val)
			if err != nil {
				return err
			}
			c.GCFrequency = d
		}
	case "enabled", "gc_enabled":
		b, err := parseBool(val)
		if err != nil {
			return err
		}
		c.GCEnabled = b
	case "min_free_percent":
		n, err := strconv.Atoi(strings.TrimSuffix(val, "%"))
		if err != nil || n < 0 || n > 95 {
			return fmt.Errorf("invalid percentage %q (expected 0-95)", val)
		}
		c.MinFreePercent = n
	case "mod_max_unused":
		d, err := ParseDuration(val)
		if err != nil {
			return err
		}
		c.ModMaxUnused = d
	default:
		// Ignore unknown keys gracefully for forward compatibility.
	}
	return nil
}

// ParseSize parses human-readable sizes like "20 GiB", "500MB", "10g", "none", or raw bytes.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	if lower == "none" || lower == "unlimited" || lower == "0" {
		return 0, nil
	}
	i := 0
	for i < len(lower) && (lower[i] >= '0' && lower[i] <= '9' || lower[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	num, err := strconv.ParseFloat(lower[:i], 64)
	if err != nil || num < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	unit := strings.TrimSpace(lower[i:])
	var mult float64
	switch unit {
	case "", "b", "bytes":
		mult = 1
	case "k", "kb":
		mult = 1e3
	case "ki", "kib":
		mult = 1024
	case "m", "mb":
		mult = 1e6
	case "mi", "mib":
		mult = 1024 * 1024
	case "g", "gb":
		mult = 1e9
	case "gi", "gib":
		mult = 1024 * 1024 * 1024
	case "t", "tb":
		mult = 1e12
	case "ti", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown size unit %q in %q", unit, s)
	}
	return int64(num * mult), nil
}

// ParseDuration parses Go durations ("1h", "30m") as well as human spans ("7d", "7 days", "1 week", "none").
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	if lower == "none" || lower == "off" || lower == "0" {
		return 0, nil
	}
	if d, err := time.ParseDuration(lower); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("duration must be non-negative: %q", s)
		}
		return d, nil
	}
	i := 0
	for i < len(lower) && (lower[i] >= '0' && lower[i] <= '9' || lower[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	num, err := strconv.ParseFloat(lower[:i], 64)
	if err != nil || num < 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	unit := strings.TrimSpace(lower[i:])
	var mult time.Duration
	switch unit {
	case "s", "sec", "secs", "second", "seconds":
		mult = time.Second
	case "m", "min", "mins", "minute", "minutes":
		mult = time.Minute
	case "h", "hr", "hrs", "hour", "hours":
		mult = time.Hour
	case "d", "day", "days":
		mult = 24 * time.Hour
	case "w", "wk", "wks", "week", "weeks":
		mult = 7 * 24 * time.Hour
	case "mo", "month", "months":
		mult = 30 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("unknown duration unit %q in %q", unit, s)
	}
	return time.Duration(num * float64(mult)), nil
}

// FormatBytes formats a byte count in human-readable GiB/MiB/KiB units.
func FormatBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
		tib = 1024 * gib
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.2f TiB", float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", s)
	}
}

func stripComment(line string) string {
	inQuote := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inQuote != 0 {
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == '#' {
			return line[:i]
		}
	}
	return line
}

func unquote(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func expandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
