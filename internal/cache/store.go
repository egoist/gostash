package cache

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	actionEntryVersion = "v1"
	mtimeTouchInterval = 1 * time.Hour
	lastGCFileName     = "gc-last"
	gcLockFileName     = "gc.lock"
	tmpDirName         = "tmp"
)

// Entry represents a cached build artifact returned by Get.
type Entry struct {
	OutputID []byte
	Size     int64
	Time     time.Time
	DiskPath string
}

// Stats summarizes the current state of the on-disk cache.
type Stats struct {
	Dir         string
	Actions     int
	Blobs       int
	ActionBytes int64
	BlobBytes   int64
	TotalBytes  int64
	LastGC      time.Time
}

// Store is a content-addressed, concurrency-safe sharded disk cache compatible with GOCACHEPROG.
type Store struct {
	dir string
	seq atomic.Uint64
	now func() time.Time
}

// Open initializes a Store rooted at dir.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve cache dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(abs, tmpDirName), 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	return &Store{
		dir: abs,
		now: time.Now,
	}, nil
}

// Dir returns the absolute cache root path.
func (s *Store) Dir() string {
	return s.dir
}

func (s *Store) actionPath(actionHex string) string {
	return filepath.Join(s.dir, actionHex[:2], actionHex+"-a")
}

func (s *Store) blobPath(outputHex string) string {
	return filepath.Join(s.dir, outputHex[:2], outputHex+"-d")
}

// Get looks up actionID in the cache. Returns (nil, nil) on a miss.
func (s *Store) Get(actionID []byte) (*Entry, error) {
	if len(actionID) < 2 {
		return nil, nil
	}
	actionHex := hex.EncodeToString(actionID)
	aPath := s.actionPath(actionHex)
	data, err := os.ReadFile(aPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	outputHex, size, putTime, ok := parseActionEntry(string(data))
	if !ok {
		return nil, nil
	}
	outBytes, err := hex.DecodeString(outputHex)
	if err != nil || len(outputHex) < 2 {
		return nil, nil
	}
	bPath := s.blobPath(outputHex)
	info, err := os.Stat(bPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if info.Size() != size {
		return nil, nil
	}

	now := s.now()
	touchIfStale(aPath, now)
	touchIfStaleInfo(bPath, info, now)

	return &Entry{
		OutputID: outBytes,
		Size:     size,
		Time:     putTime,
		DiskPath: bPath,
	}, nil
}

// Put stores the artifact body under outputID and indexes it by actionID.
// Returns the absolute DiskPath of the stored output blob.
func (s *Store) Put(actionID, outputID []byte, body io.Reader, size int64) (string, error) {
	if len(actionID) < 2 || len(outputID) < 2 {
		return "", fmt.Errorf("invalid action or output id length")
	}
	actionHex := hex.EncodeToString(actionID)
	outputHex := hex.EncodeToString(outputID)

	bPath := s.blobPath(outputHex)
	aPath := s.actionPath(actionHex)

	if err := os.MkdirAll(filepath.Dir(bPath), 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(aPath), 0o755); err != nil {
		return "", err
	}

	// Stream body into a temp file first so we always consume the entire stream
	// and never leave partial files visible to concurrent readers.
	tmpBlob, err := s.createTemp()
	if err != nil {
		return "", err
	}
	tmpBlobPath := tmpBlob.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpBlobPath)
		}
	}()

	var written int64
	if size > 0 && body != nil {
		written, err = io.Copy(tmpBlob, body)
		if err != nil {
			_ = tmpBlob.Close()
			return "", fmt.Errorf("write cache body: %w", err)
		}
	}
	if err := tmpBlob.Close(); err != nil {
		return "", err
	}
	if written != size {
		return "", fmt.Errorf("short cache body write: wrote %d bytes, expected %d", written, size)
	}

	now := s.now()
	if info, err := os.Stat(bPath); err == nil && info.Size() == size {
		// Identical content-addressed blob already exists; keep existing inode intact.
		touchIfStaleInfo(bPath, info, now)
	} else {
		if err := os.Rename(tmpBlobPath, bPath); err != nil {
			return "", fmt.Errorf("commit cache blob: %w", err)
		}
		cleanupTmp = false
	}

	entryText := fmt.Sprintf("%s %s %d %d\n", actionEntryVersion, outputHex, size, now.UnixNano())
	if err := s.writeFileAtomic(aPath, []byte(entryText)); err != nil {
		return "", fmt.Errorf("commit action entry: %w", err)
	}

	return bPath, nil
}

func (s *Store) createTemp() (*os.File, error) {
	tmpDir := filepath.Join(s.dir, tmpDirName)
	id := s.seq.Add(1)
	name := filepath.Join(tmpDir, fmt.Sprintf("%d-%d", os.Getpid(), id))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		// Ensure tmp dir exists in case it was cleaned externally.
		if mkErr := os.MkdirAll(tmpDir, 0o755); mkErr == nil {
			f, err = os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		}
	}
	return f, err
}

func (s *Store) writeFileAtomic(dst string, data []byte) error {
	f, err := s.createTemp()
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// LastGC returns the timestamp of the last completed GC pass, or zero time if never run.
func (s *Store) LastGC() time.Time {
	data, err := os.ReadFile(filepath.Join(s.dir, lastGCFileName))
	if err != nil {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// NeedsGC reports whether an automatic GC pass is due given freq.
func (s *Store) NeedsGC(freq time.Duration) bool {
	if freq < 0 {
		return false
	}
	if freq == 0 {
		return true
	}
	last := s.LastGC()
	if last.IsZero() {
		return true
	}
	return s.now().Sub(last) >= freq
}

// Stats walks the cache buckets and returns entry counts and disk usage.
func (s *Store) Stats() (*Stats, error) {
	st := &Stats{
		Dir:    s.dir,
		LastGC: s.LastGC(),
	}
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
			switch {
			case strings.HasSuffix(name, "-a"):
				st.Actions++
				st.ActionBytes += info.Size()
			case strings.HasSuffix(name, "-d"):
				st.Blobs++
				st.BlobBytes += info.Size()
			}
		}
	}
	st.TotalBytes = st.ActionBytes + st.BlobBytes
	return st, nil
}

func parseActionEntry(raw string) (outputHex string, size int64, putTime time.Time, ok bool) {
	fields := strings.Fields(raw)
	if len(fields) != 4 || fields[0] != actionEntryVersion {
		return "", 0, time.Time{}, false
	}
	sz, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || sz < 0 {
		return "", 0, time.Time{}, false
	}
	ns, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return "", 0, time.Time{}, false
	}
	return fields[1], sz, time.Unix(0, ns), true
}

func touchIfStale(path string, now time.Time) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	touchIfStaleInfo(path, info, now)
}

func touchIfStaleInfo(path string, info os.FileInfo, now time.Time) {
	if now.Sub(info.ModTime()) >= mtimeTouchInterval {
		_ = os.Chtimes(path, now, now)
	}
}
