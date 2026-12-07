package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/gostash/internal/cache"
)

// TestEndToEndWorktreeSharing builds the real gostash binary, points `go build` at it
// via GOCACHEPROG, and verifies that two separate git worktrees of the same repo share
// compiled packages with zero recompilation on the second worktree.
func TestEndToEndWorktreeSharing(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "gostash")

	// Build gostash binary.
	buildBin := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildBin.CombinedOutput(); err != nil {
		t.Fatalf("build gostash: %v\n%s", err, out)
	}

	// Create a git repository with a small multi-package Go module.
	wt1 := filepath.Join(tmp, "wt1")
	wt2 := filepath.Join(tmp, "wt2")
	mustMkdir(t, filepath.Join(wt1, "internal", "greet"))
	mustWrite(t, filepath.Join(wt1, "go.mod"), "module example.com/worktreedemo\n\ngo 1.24\n")
	mustWrite(t, filepath.Join(wt1, "internal", "greet", "greet.go"), `package greet

func Hello() string { return "hello from gostash" }
`)
	mustWrite(t, filepath.Join(wt1, "main.go"), `package main

import (
	"fmt"
	"example.com/worktreedemo/internal/greet"
)

func main() {
	fmt.Println(greet.Hello())
}
`)

	runGit(t, wt1, "init", "-b", "main")
	runGit(t, wt1, "config", "user.email", "test@example.com")
	runGit(t, wt1, "config", "user.name", "Test")
	runGit(t, wt1, "add", ".")
	runGit(t, wt1, "commit", "-m", "init")
	runGit(t, wt1, "worktree", "add", "-b", "branch-2", wt2, "HEAD")

	cacheDir := filepath.Join(tmp, "stash-cache")
	env := append(os.Environ(),
		"GOSTASH_DIR="+cacheDir,
		"GOSTASH_GC_ENABLED=false",
		"GOCACHEPROG="+binPath+" prog",
		"GOFLAGS=-trimpath",
	)

	// Build in worktree 1 (cold cache -> compiles internal/greet and main).
	out1 := runGoBuild(t, wt1, filepath.Join(tmp, "app1"), env)
	if !strings.Contains(out1, "example.com/worktreedemo/internal/greet") {
		t.Fatalf("expected worktree 1 to compile internal/greet, output:\n%s", out1)
	}

	// Verify cache actually populated.
	store, err := cache.Open(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	st1, err := store.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st1.Actions == 0 || st1.Blobs == 0 {
		t.Fatalf("expected populated gostash cache, got %+v", st1)
	}

	// Build in worktree 2 (different directory, same commit -> 100% cache hit!).
	out2 := runGoBuild(t, wt2, filepath.Join(tmp, "app2"), env)
	if strings.Contains(out2, "example.com/worktreedemo/internal/greet") {
		t.Fatalf("expected worktree 2 to reuse cached internal/greet, but it recompiled:\n%s", out2)
	}
	if strings.Contains(out2, "example.com/worktreedemo\n") {
		t.Fatalf("expected worktree 2 to reuse cached main package, but it recompiled:\n%s", out2)
	}

	// Verify the built binary from worktree 2 runs properly.
	runOut, err := exec.Command(filepath.Join(tmp, "app2")).CombinedOutput()
	if err != nil {
		t.Fatalf("run app2: %v\n%s", err, runOut)
	}
	if strings.TrimSpace(string(runOut)) != "hello from gostash" {
		t.Errorf("unexpected app2 output: %q", string(runOut))
	}
}

func runGoBuild(t *testing.T, dir, outBin string, env []string) string {
	t.Helper()
	cmd := exec.Command("go", "build", "-v", "-o", outBin, ".")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build in %s failed: %v\n%s", dir, err, out)
	}
	return string(out)
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
