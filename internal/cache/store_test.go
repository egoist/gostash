package cache

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/gostash/internal/config"
)

func sha(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func TestStorePutGetDedup(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Miss initially.
	got, err := s.Get(sha("a1"))
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("expected miss, got %+v", got)
	}

	body := []byte("compiled-package-bytes")
	outID := sha(string(body))
	p1, err := s.Put(sha("a1"), outID, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	// Second action with identical output deduplicates blob.
	p2, err := s.Put(sha("a2"), outID, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if p1 != p2 {
		t.Errorf("expected deduplicated blob path, got %q vs %q", p1, p2)
	}

	// Empty body (size 0).
	emptyID := sha("")
	pEmpty, err := s.Put(sha("a-empty"), emptyID, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	eEmpty, err := s.Get(sha("a-empty"))
	if err != nil || eEmpty == nil {
		t.Fatalf("expected hit for empty body, err=%v", err)
	}
	if eEmpty.Size != 0 || eEmpty.DiskPath != pEmpty {
		t.Errorf("unexpected empty entry: %+v", eEmpty)
	}

	st, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Actions != 3 || st.Blobs != 2 {
		t.Errorf("Stats = %+v, want 3 actions and 2 blobs", st)
	}
}

func TestGCAgeSizeAndGraceWindow(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return baseNow }

	putAged := func(name string, payloadSize int, age time.Duration) {
		t.Helper()
		payload := bytes.Repeat([]byte(name[:1]), payloadSize)
		outID := sha(name + "-out")
		actID := sha(name + "-act")
		bPath, err := s.Put(actID, outID, bytes.NewReader(payload), int64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		ts := baseNow.Add(-age)
		_ = os.Chtimes(bPath, ts, ts)
		aPath := s.actionPath(bytesToHex(actID))
		_ = os.Chtimes(aPath, ts, ts)
	}

	// 1. Expired (> 7d) -> evicted by age.
	putAged("old", 1000, 10*24*time.Hour)
	// 2. Medium age (3d) -> evicted by size cap.
	putAged("mid", 1000, 3*24*time.Hour)
	// 3. Recent (2h) -> kept.
	putAged("recent", 1000, 2*time.Hour)
	// 4. Active (5m) -> protected by 1h grace window even if over size cap.
	putAged("active", 1000, 5*time.Minute)

	cfg := &config.Config{
		Dir:            s.Dir(),
		MaxSize:        2200, // fits ~2 blobs (recent + active), not 3
		MaxUnused:      7 * 24 * time.Hour,
		GCFrequency:    time.Hour,
		GraceWindow:    time.Hour,
		EmergencyGrace: 10 * time.Minute,
		MinFreePercent: 0,
		GCEnabled:      true,
	}

	res, err := s.GC(cfg, GCOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.ActionsRemoved != 2 || res.BlobsRemoved != 2 {
		t.Fatalf("unexpected GC result: %+v", res)
	}

	if e, _ := s.Get(sha("old-act")); e != nil {
		t.Error("expected old entry to be evicted")
	}
	if e, _ := s.Get(sha("mid-act")); e != nil {
		t.Error("expected mid entry to be LRU-evicted for size cap")
	}
	if e, _ := s.Get(sha("recent-act")); e == nil {
		t.Error("expected recent entry to survive")
	}
	if e, _ := s.Get(sha("active-act")); e == nil {
		t.Error("expected active entry to be protected by grace window")
	}
}

func TestGCDiskPressure(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return baseNow }

	payload := bytes.Repeat([]byte("x"), 2000)
	actID := sha("pressure-act")
	outID := sha("pressure-out")
	bPath, err := s.Put(actID, outID, bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	// 20 minutes old: protected by normal 1h grace window, but evictable under emergency 10m grace.
	ts := baseNow.Add(-20 * time.Minute)
	_ = os.Chtimes(bPath, ts, ts)
	_ = os.Chtimes(s.actionPath(bytesToHex(actID)), ts, ts)

	cfg := &config.Config{
		Dir:            s.Dir(),
		MaxSize:        100 * 1024 * 1024,
		MaxUnused:      7 * 24 * time.Hour,
		GCFrequency:    time.Hour,
		GraceWindow:    time.Hour,
		EmergencyGrace: 10 * time.Minute,
		MinFreePercent: 5,
		MaxMinFree:     20 * 1024 * 1024 * 1024,
		GCEnabled:      true,
	}

	res, err := s.GC(cfg, GCOptions{
		Force: true,
		DiskSpace: func(string) (uint64, uint64, error) {
			// Simulate 1% free disk space (below 5% threshold).
			return 1000, 100000, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DiskPressureHit {
		t.Error("expected DiskPressureHit = true")
	}
	if res.BlobsRemoved != 1 {
		t.Errorf("expected blob evicted under disk pressure, got %+v", res)
	}
}

func TestPruneModCache(t *testing.T) {
	modDir := t.TempDir()
	oldMod := filepath.Join(modDir, "github.com", "example", "old@v1.0.0")
	newMod := filepath.Join(modDir, "github.com", "example", "new@v2.0.0")
	for _, d := range []string{oldMod, newMod} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(d, "go.mod")
		if err := os.WriteFile(f, []byte("module x\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldTime := now.Add(-45 * 24 * time.Hour)
	_ = os.Chtimes(filepath.Join(oldMod, "go.mod"), oldTime, oldTime)
	_ = os.Chtimes(oldMod, oldTime, oldTime)
	// Make oldMod read-only like Go's module cache.
	_ = os.Chmod(oldMod, 0o555)
	defer os.Chmod(oldMod, 0o755)

	removed, freed := pruneModCache(modDir, now, 30*24*time.Hour, false)
	if removed != 1 || freed == 0 {
		t.Fatalf("pruneModCache removed=%d freed=%d, want 1 and >0", removed, freed)
	}
	if _, err := os.Stat(oldMod); !os.IsNotExist(err) {
		t.Error("expected oldMod to be removed")
	}
	if _, err := os.Stat(newMod); err != nil {
		t.Error("expected newMod to remain")
	}
}

func bytesToHex(b []byte) string {
	const hextable = "0123456789abcdef"
	dst := make([]byte, len(b)*2)
	for i, v := range b {
		dst[i*2] = hextable[v>>4]
		dst[i*2+1] = hextable[v&0x0f]
	}
	return string(dst)
}
