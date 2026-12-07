# gostash

**Stop cleaning your Go build cache.**

A drop-in `GOCACHEPROG` build cache for Go (Go 1.24+) designed for machines running many `git worktree`s and AI agents—without needing to fork the `go` toolchain.

## What it does

- **Shares local package builds across `git worktree`s.** By default, Go mixes absolute package paths into compile hashes, causing worktrees of the same commit to recompile your own packages from scratch. `gostash install` enables `-trimpath` in `GOFLAGS` so worktrees share compiled artifacts.
- **Size-capped, self-cleaning build cache.** Stock Go only trims `GOCACHE` by age (5 days) with no size cap. `gostash` keeps your build cache under a hard LRU size limit (default `20 GiB`) and age limit (default `7 days`).
- **Disk-pressure protection.** When free disk space drops below 5% (capped at `20 GiB`), `gostash` aggressively evicts older entries so builds don't fail with a full disk.
- **Zero-latency background GC.** On `close`, if a sweep is due (at most once per hour by default), `gostash` spawns a detached, lock-serialized background GC process so `go build` exits immediately.
- **Safe under parallel agents.** Atomic temp-file writes, content-addressed blob deduplication, and a 1-hour grace window ensure active concurrent `go` processes never lose files out from under them.
- **Zero external dependencies.** Built purely on the Go standard library.

## Install

```sh
go install github.com/egoist/gostash/cmd/gostash@latest
gostash install
```

Or build locally from this repo:

```sh
go build -o ~/go/bin/gostash ./cmd/gostash
gostash install
```

`gostash install` configures `go env`:
- `GOCACHEPROG=<path-to-gostash> prog`
- `GOFLAGS=-trimpath` (pass `--no-trimpath` to skip; your existing flags are preserved)

To revert cleanly to your original Go environment:

```sh
gostash uninstall
```

## Usage

```sh
gostash status                   # Cache usage, limits, GOMODCACHE size, active go env
gostash gc                       # Run garbage collection now
gostash gc --dry-run             # Preview what would be evicted
gostash gc --modcache            # Also prune unused modules in GOMODCACHE (>30d)
gostash config --init            # Create ~/.config/gostash/config.toml
```

## Configuration

Everything works out of the box with sensible defaults. To customize, run `gostash config --init` and edit `~/.config/gostash/config.toml`:

```toml
# dir = "~/.cache/gostash"
max-size = "20 GiB"
max-unused = "7 days"

[gc]
enabled = true
frequency = "1 hour"     # or "always", "never"
min-free-percent = 5

# Optional: prune unused unpacked modules in GOMODCACHE ("0" = disabled)
mod-max-unused = "0"
```

Environment variable overrides:
- `GOSTASH_DIR`
- `GOSTASH_MAX_SIZE`
- `GOSTASH_MAX_UNUSED`
- `GOSTASH_GC_FREQUENCY`
- `GOSTASH_GC_ENABLED`
- `GOSTASH_MIN_FREE_PERCENT`
- `GOSTASH_MOD_MAX_UNUSED`
- `GOSTASH_CONFIG`
