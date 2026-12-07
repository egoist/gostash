package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/egoist/gostash/internal/cache"
	"github.com/egoist/gostash/internal/config"
	"github.com/egoist/gostash/internal/prog"
	"github.com/egoist/gostash/internal/setup"
)

var version = "0.0.1"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "gostash: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}

	switch args[0] {
	case "prog":
		return runProg()
	case "install":
		return runInstall(args[1:])
	case "uninstall":
		return runUninstall()
	case "status":
		return runStatus()
	case "gc":
		return runGC(args[1:])
	case "config":
		return runConfig(args[1:])
	case "version", "-v", "--version":
		fmt.Printf("gostash %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		return fmt.Errorf("unknown command %q (run `gostash help`)", args[0])
	}
}

func runProg() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := cache.Open(cfg.Dir)
	if err != nil {
		return err
	}
	return prog.NewServer(store, cfg).Serve(os.Stdin, os.Stdout)
}

func runInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	noTrimpath := fs.Bool("no-trimpath", false, "do not add -trimpath to GOFLAGS")
	if err := fs.Parse(args); err != nil {
		return err
	}

	res, err := setup.Install(setup.InstallOptions{
		Trimpath: !*noTrimpath,
	})
	if err != nil {
		return err
	}

	fmt.Printf("Installed gostash into Go environment:\n")
	fmt.Printf("  GOCACHEPROG = %s\n", res.GOCACHEPROG)
	if res.TrimpathSet {
		fmt.Printf("  GOFLAGS     = %s\n", res.GOFLAGS)
	} else {
		fmt.Printf("  GOFLAGS     = (unchanged; worktree sharing requires -trimpath)\n")
	}
	fmt.Printf("\nRun `gostash status` to inspect your cache, or `gostash uninstall` to revert.\n")
	return nil
}

func runUninstall() error {
	if err := setup.Uninstall(""); err != nil {
		return err
	}
	fmt.Println("Uninstalled gostash and restored your previous Go environment settings.")
	return nil
}

func runStatus() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := cache.Open(cfg.Dir)
	if err != nil {
		return err
	}
	st, err := store.Stats()
	if err != nil {
		return err
	}
	env, _ := setup.CurrentGoEnv()
	cfgPath, _ := config.ConfigFilePath()

	activeStr := "inactive (run `gostash install`)"
	trimStr := "off"
	modDir := ""
	if env != nil {
		if setup.IsActiveProg(env.GOCACHEPROG) {
			activeStr = "active (" + env.GOCACHEPROG + ")"
		} else if env.GOCACHEPROG != "" {
			activeStr = "other (" + env.GOCACHEPROG + ")"
		}
		if setup.HasTrimpath(env.GOFLAGS) {
			trimStr = "on (worktrees share local builds)"
		} else {
			trimStr = "off (worktrees rebuild local packages)"
		}
		modDir = env.GOMODCACHE
	}

	maxSizeStr := "unlimited"
	if cfg.MaxSize > 0 {
		maxSizeStr = config.FormatBytes(cfg.MaxSize)
	}
	maxUnusedStr := "unlimited"
	if cfg.MaxUnused > 0 {
		maxUnusedStr = formatDuration(cfg.MaxUnused)
	}
	lastGCStr := "never"
	if !st.LastGC.IsZero() {
		lastGCStr = fmt.Sprintf("%s (%s ago)", st.LastGC.Format(time.RFC3339), time.Since(st.LastGC).Round(time.Second))
	}

	fmt.Printf("gostash %s\n\n", version)
	fmt.Printf("GOCACHEPROG : %s\n", activeStr)
	fmt.Printf("Trimpath    : %s\n", trimStr)
	fmt.Printf("Cache dir   : %s\n", st.Dir)
	fmt.Printf("Cache size  : %s / %s (%d actions, %d blobs)\n",
		config.FormatBytes(st.TotalBytes), maxSizeStr, st.Actions, st.Blobs)
	fmt.Printf("Max unused  : %s\n", maxUnusedStr)
	fmt.Printf("GC status   : enabled=%v, frequency=%s, min-free=%d%%\n",
		cfg.GCEnabled, formatGCFreq(cfg.GCFrequency), cfg.MinFreePercent)
	fmt.Printf("Last GC     : %s\n", lastGCStr)
	if modDir != "" {
		if modSize, err := cache.ModCacheSize(modDir); err == nil {
			fmt.Printf("GOMODCACHE  : %s (%s)\n", config.FormatBytes(modSize), modDir)
		}
	}
	if cfgPath != "" {
		exists := ""
		if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
			exists = " (using defaults)"
		}
		fmt.Printf("Config file : %s%s\n", cfgPath, exists)
	}
	return nil
}

func runGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	background := fs.Bool("background", false, "run as automatic throttled background GC")
	dryRun := fs.Bool("dry-run", false, "show what would be removed without deleting files")
	includeMod := fs.Bool("modcache", false, "also prune unused module directories in GOMODCACHE")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := cache.Open(cfg.Dir)
	if err != nil {
		return err
	}

	res, err := store.GC(cfg, cache.GCOptions{
		Force:           !*background,
		DryRun:          *dryRun,
		IncludeModCache: *includeMod,
	})
	if err != nil {
		return err
	}
	if *background {
		return nil
	}
	if res.Skipped {
		fmt.Println("GC skipped (another GC is currently running).")
		return nil
	}

	prefix := "Collected"
	if *dryRun {
		prefix = "Would collect"
	}
	fmt.Printf("%s %s in %s (%d actions, %d blobs, %d temp files removed; %s remaining)\n",
		prefix,
		config.FormatBytes(res.BytesFreed),
		res.Duration.Round(time.Millisecond),
		res.ActionsRemoved,
		res.BlobsRemoved,
		res.TempRemoved,
		config.FormatBytes(res.BytesAfter),
	)
	if res.DiskPressureHit {
		fmt.Println("Note: disk-pressure threshold triggered; applied aggressive eviction.")
	}
	if res.ModDirsRemoved > 0 {
		fmt.Printf("GOMODCACHE: %s %s (%d module dirs)\n",
			prefix, config.FormatBytes(res.ModBytesFreed), res.ModDirsRemoved)
	}
	return nil
}

func runConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	initFile := fs.Bool("init", false, "write a default config.toml if one does not exist")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfgPath, err := config.ConfigFilePath()
	if err != nil {
		return err
	}
	if *initFile {
		if _, err := os.Stat(cfgPath); err == nil {
			fmt.Printf("Config already exists at %s\n", cfgPath)
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			return err
		}
		sample := `# gostash configuration
# All settings have sensible zero-config defaults.

# Cache directory (defaults to ~/.cache/gostash or ~/Library/Caches/gostash)
# dir = "~/.cache/gostash"

# Maximum build cache size (LRU-evicted once exceeded; "none" disables size cap)
max-size = "20 GiB"

# Evict build entries not used for this long
max-unused = "7 days"

[gc]
enabled = true
frequency = "1 hour"     # or "always", "never"
min-free-percent = 5     # emergency eviction when free disk drops below 5% (capped at 20 GiB)

# Optional: prune unused unpacked modules in GOMODCACHE (0 = disabled)
mod-max-unused = "0"
`
		if err := os.WriteFile(cfgPath, []byte(sample), 0o644); err != nil {
			return err
		}
		fmt.Printf("Wrote default config to %s\n", cfgPath)
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fmt.Printf("config-file      = %s\n", cfgPath)
	fmt.Printf("dir              = %s\n", cfg.Dir)
	fmt.Printf("max-size         = %s\n", config.FormatBytes(cfg.MaxSize))
	fmt.Printf("max-unused       = %s\n", formatDuration(cfg.MaxUnused))
	fmt.Printf("gc.enabled       = %v\n", cfg.GCEnabled)
	fmt.Printf("gc.frequency     = %s\n", formatGCFreq(cfg.GCFrequency))
	fmt.Printf("gc.min-free      = %d%%\n", cfg.MinFreePercent)
	fmt.Printf("mod-max-unused   = %s\n", formatDuration(cfg.ModMaxUnused))
	return nil
}

func formatGCFreq(d time.Duration) string {
	switch {
	case d < 0:
		return "never"
	case d == 0:
		return "always"
	default:
		return formatDuration(d)
	}
}

func formatDuration(d time.Duration) string {
	if d == 0 {
		return "off"
	}
	if d%(24*time.Hour) == 0 {
		days := int(d / (24 * time.Hour))
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	if d%time.Hour == 0 {
		hours := int(d / time.Hour)
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	if d%time.Minute == 0 {
		mins := int(d / time.Minute)
		if mins == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", mins)
	}
	return d.String()
}

func printUsage() {
	fmt.Print(`gostash — A self-cleaning, size-capped Go build cache for git worktrees and AI agents.

Usage:
  gostash install [--no-trimpath]   Wire gostash into Go via GOCACHEPROG (and -trimpath)
  gostash uninstall                 Restore previous GOCACHEPROG and GOFLAGS
  gostash status                    Show cache usage, limits, and active Go env
  gostash gc [--dry-run] [--modcache]  Run garbage collection now
  gostash config [--init]           Print effective config or create config.toml
  gostash prog                      Run as a GOCACHEPROG helper (invoked by go)
  gostash version                   Print version
`)
}
