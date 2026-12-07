package cache

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/gostash/internal/config"
)

// GCOptions customizes a garbage-collection run.
type GCOptions struct {
	// Force bypasses the GCFrequency check.
	Force bool
	// DryRun computes what would be deleted without removing files.
	DryRun bool
	// IncludeModCache enables pruning unused modules in GOMODCACHE even if config.ModMaxUnused is 0.
	IncludeModCache bool
	// ModCacheDir overrides the detected GOMODCACHE directory (mainly for tests).
	ModCacheDir string
	// DiskSpace overrides filesystem free-space probing (mainly for tests).
	DiskSpace func(path string) (avail, total uint64, err error)
}

// GCResult summarizes what a GC pass removed.
type GCResult struct {
	Skipped           bool
	ActionsBefore     int
	ActionsRemoved    int
	BlobsBefore       int
	BlobsRemoved      int
	TempRemoved       int
	BytesBefore       int64
	BytesFreed        int64
	BytesAfter        int64
	ModDirsRemoved    int
	ModBytesFreed     int64
	DiskPressureHit   bool
	Duration          time.Duration
}

type actionItem struct {
	path      string
	outputHex string
	size      int64
	mtime     time.Time
	lastUse   time.Time
	removed   bool
}

type blobItem struct {
	path      string
	outputHex string
	size      int64
	mtime     time.Time
	refCount  int
	removed   bool
}

// GC runs an age-, size-, and disk-pressure-bounded cleanup of the cache.
func (s *Store) GC(cfg *config.Config, opts GCOptions) (*GCResult, error) {
	start := time.Now()
	now := s.now()
	res := &GCResult{}

	if !opts.Force {
		if !cfg.GCEnabled || !s.NeedsGC(cfg.GCFrequency) {
			res.Skipped = true
			return res, nil
		}
	}

	lockPath := filepath.Join(s.dir, gcLockFileName)
	lockFile, err := tryLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire gc lock: %w", err)
	}
	if lockFile == nil {
		res.Skipped = true
		return res, nil
	}
	defer unlockFile(lockFile)

	// Re-check frequency under lock so concurrent triggers don't double-run.
	if !opts.Force && !s.NeedsGC(cfg.GCFrequency) {
		res.Skipped = true
		return res, nil
	}

	if !opts.DryRun {
		_ = s.writeFileAtomic(filepath.Join(s.dir, lastGCFileName), []byte(strconv.FormatInt(now.Unix(), 10)+"\n"))
	}

	removeFile := func(p string) bool {
		if opts.DryRun {
			return true
		}
		return os.Remove(p) == nil
	}

	// Pass 0: Sweep stale temp files older than grace window (at least 1 hour).
	tmpGrace := cfg.GraceWindow
	if tmpGrace < time.Hour && cfg.GraceWindow > 0 {
		tmpGrace = time.Hour
	}
	if tmpEntries, err := os.ReadDir(filepath.Join(s.dir, tmpDirName)); err == nil {
		for _, de := range tmpEntries {
			info, err := de.Info()
			if err != nil || info.IsDir() {
				continue
			}
			if now.Sub(info.ModTime()) >= tmpGrace {
				if removeFile(filepath.Join(s.dir, tmpDirName, de.Name())) {
					res.TempRemoved++
				}
			}
		}
	}

	// Pass 1: Scan all 256 sharded buckets.
	var actions []*actionItem
	blobs := make(map[string]*blobItem)

	for i := 0; i < 256; i++ {
		bucket := filepath.Join(s.dir, fmt.Sprintf("%02x", i))
		entries, err := os.ReadDir(bucket)
		if err != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			info, err := de.Info()
			if err != nil || info.IsDir() {
				continue
			}
			full := filepath.Join(bucket, name)
			switch {
			case strings.HasSuffix(name, "-d"):
				outHex := strings.TrimSuffix(name, "-d")
				blobs[outHex] = &blobItem{
					path:      full,
					outputHex: outHex,
					size:      info.Size(),
					mtime:     info.ModTime(),
				}
				res.BlobsBefore++
				res.BytesBefore += info.Size()
			case strings.HasSuffix(name, "-a"):
				raw, err := os.ReadFile(full)
				if err != nil {
					continue
				}
				outHex, _, _, ok := parseActionEntry(string(raw))
				if !ok {
					// Corrupt action entry; drop if outside grace window.
					if now.Sub(info.ModTime()) >= cfg.GraceWindow {
						if removeFile(full) {
							res.ActionsRemoved++
							res.BytesFreed += info.Size()
						}
					}
					continue
				}
				actions = append(actions, &actionItem{
					path:      full,
					outputHex: outHex,
					size:      info.Size(),
					mtime:     info.ModTime(),
					lastUse:   info.ModTime(),
				})
				res.ActionsBefore++
				res.BytesBefore += info.Size()
			}
		}
	}

	// Link actions to blobs and compute effective last-use time.
	for _, a := range actions {
		if b, ok := blobs[a.outputHex]; ok {
			b.refCount++
			if b.mtime.After(a.lastUse) {
				a.lastUse = b.mtime
			}
		} else {
			// Dangling action pointing to a missing blob.
			if now.Sub(a.mtime) >= cfg.GraceWindow {
				if removeFile(a.path) {
					a.removed = true
					res.ActionsRemoved++
					res.BytesFreed += a.size
				}
			}
		}
	}

	totalBytes := res.BytesBefore - res.BytesFreed

	evictAction := func(a *actionItem, grace time.Duration) {
		if a.removed {
			return
		}
		if now.Sub(a.lastUse) < grace {
			return
		}
		if removeFile(a.path) {
			a.removed = true
			res.ActionsRemoved++
			res.BytesFreed += a.size
			totalBytes -= a.size
			if b, ok := blobs[a.outputHex]; ok && !b.removed {
				b.refCount--
				if b.refCount <= 0 && now.Sub(b.mtime) >= grace {
					if removeFile(b.path) {
						b.removed = true
						res.BlobsRemoved++
						res.BytesFreed += b.size
						totalBytes -= b.size
					}
				}
			}
		}
	}

	// Pass 2: Age-based eviction.
	if cfg.MaxUnused > 0 {
		for _, a := range actions {
			if !a.removed && now.Sub(a.lastUse) >= cfg.MaxUnused {
				evictAction(a, cfg.GraceWindow)
			}
		}
	}

	// Pass 3: Remove unreferenced (orphan) output blobs outside grace window.
	for _, b := range blobs {
		if !b.removed && b.refCount <= 0 && now.Sub(b.mtime) >= cfg.GraceWindow {
			if removeFile(b.path) {
				b.removed = true
				res.BlobsRemoved++
				res.BytesFreed += b.size
				totalBytes -= b.size
			}
		}
	}

	// Pass 4: LRU eviction down to cfg.MaxSize.
	sort.Slice(actions, func(i, j int) bool {
		return actions[i].lastUse.Before(actions[j].lastUse)
	})
	if cfg.MaxSize > 0 && totalBytes > cfg.MaxSize {
		for _, a := range actions {
			if totalBytes <= cfg.MaxSize {
				break
			}
			evictAction(a, cfg.GraceWindow)
		}
		// Also sweep any remaining orphan blobs if size is still over limit.
		if totalBytes > cfg.MaxSize {
			var orphans []*blobItem
			for _, b := range blobs {
				if !b.removed && b.refCount <= 0 {
					orphans = append(orphans, b)
				}
			}
			sort.Slice(orphans, func(i, j int) bool {
				return orphans[i].mtime.Before(orphans[j].mtime)
			})
			for _, b := range orphans {
				if totalBytes <= cfg.MaxSize {
					break
				}
				if now.Sub(b.mtime) >= cfg.GraceWindow && removeFile(b.path) {
					b.removed = true
					res.BlobsRemoved++
					res.BytesFreed += b.size
					totalBytes -= b.size
				}
			}
		}
	}

	// Pass 5: Emergency disk-pressure eviction (< MinFreePercent free, capped at MaxMinFree).
	if cfg.MinFreePercent > 0 {
		probe := opts.DiskSpace
		if probe == nil {
			probe = diskSpace
		}
		if avail, total, err := probe(s.dir); err == nil && total > 0 {
			minFree := (total * uint64(cfg.MinFreePercent)) / 100
			if cfg.MaxMinFree > 0 && minFree > uint64(cfg.MaxMinFree) {
				minFree = uint64(cfg.MaxMinFree)
			}
			if avail < minFree {
				res.DiskPressureHit = true
				need := int64(minFree - avail)
				freedBefore := res.BytesFreed
				for _, a := range actions {
					if res.BytesFreed-freedBefore >= need {
						break
					}
					evictAction(a, cfg.EmergencyGrace)
				}
			}
		}
	}

	// Pass 6: Optional GOMODCACHE pruning.
	modMaxUnused := cfg.ModMaxUnused
	if opts.IncludeModCache && modMaxUnused == 0 {
		modMaxUnused = 30 * 24 * time.Hour
	}
	if modMaxUnused > 0 {
		modDir := opts.ModCacheDir
		if modDir == "" {
			modDir = detectModCacheDir()
		}
		if modDir != "" {
			dirs, freed := pruneModCache(modDir, now, modMaxUnused, opts.DryRun)
			res.ModDirsRemoved = dirs
			res.ModBytesFreed = freed
		}
	}

	if totalBytes < 0 {
		totalBytes = 0
	}
	res.BytesAfter = totalBytes
	res.Duration = time.Since(start)
	return res, nil
}

func detectModCacheDir() string {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ModCacheSize calculates the total disk usage of GOMODCACHE.
func ModCacheSize(modDir string) (int64, error) {
	if modDir == "" {
		modDir = detectModCacheDir()
	}
	if modDir == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(modDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}

// pruneModCache removes unpacked module directories (`<path>@<version>`) whose newest file
// has not been modified for at least maxUnused.
func pruneModCache(modDir string, now time.Time, maxUnused time.Duration, dryRun bool) (removedDirs int, bytesFreed int64) {
	var targets []string
	_ = filepath.WalkDir(modDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if path == modDir {
			return nil
		}
		// Skip internal download/vcs cache dir to avoid corrupting in-flight downloads.
		if path == filepath.Join(modDir, "cache") {
			return filepath.SkipDir
		}
		if strings.Contains(d.Name(), "@") {
			targets = append(targets, path)
			return filepath.SkipDir
		}
		return nil
	})

	for _, dir := range targets {
		var newest time.Time
		var size int64
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			if !d.IsDir() {
				size += info.Size()
			}
			return nil
		})
		if newest.IsZero() || now.Sub(newest) < maxUnused {
			continue
		}
		if dryRun {
			removedDirs++
			bytesFreed += size
			continue
		}
		if removeReadOnlyTree(dir) == nil {
			removedDirs++
			bytesFreed += size
		}
	}
	return removedDirs, bytesFreed
}

func removeReadOnlyTree(root string) error {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	return os.RemoveAll(root)
}
