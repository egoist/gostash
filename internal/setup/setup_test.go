package setup

import (
	"path/filepath"
	"testing"
)

func TestInstallAndUninstallRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("GOENV", filepath.Join(tmp, "goenv"))
	// Clear inherited env vars so `go env -w` takes effect cleanly.
	t.Setenv("GOCACHEPROG", "")
	t.Setenv("GOFLAGS", "")

	// Pre-populate an existing GOFLAGS value to verify we preserve it.
	if err := goEnvWrite("GOFLAGS", "-mod=readonly"); err != nil {
		t.Fatal(err)
	}

	fakeExe := filepath.Join(tmp, "gostash")
	res, err := Install(InstallOptions{
		Executable: fakeExe,
		Trimpath:   true,
		StateDir:   tmp,
	})
	if err != nil {
		t.Fatalf("Install error: %v", err)
	}
	if res.GOCACHEPROG != fakeExe+" prog" {
		t.Errorf("GOCACHEPROG = %q, want %q", res.GOCACHEPROG, fakeExe+" prog")
	}
	if res.GOFLAGS != "-mod=readonly -trimpath" {
		t.Errorf("GOFLAGS = %q, want %q", res.GOFLAGS, "-mod=readonly -trimpath")
	}

	env, err := CurrentGoEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !IsActiveProg(env.GOCACHEPROG) {
		t.Errorf("expected active GOCACHEPROG, got %q", env.GOCACHEPROG)
	}
	if !HasTrimpath(env.GOFLAGS) {
		t.Errorf("expected -trimpath in GOFLAGS, got %q", env.GOFLAGS)
	}

	// Uninstall should restore original GOFLAGS and unset GOCACHEPROG.
	if err := Uninstall(tmp); err != nil {
		t.Fatalf("Uninstall error: %v", err)
	}
	envAfter, err := CurrentGoEnv()
	if err != nil {
		t.Fatal(err)
	}
	if envAfter.GOCACHEPROG != "" {
		t.Errorf("expected empty GOCACHEPROG after uninstall, got %q", envAfter.GOCACHEPROG)
	}
	if envAfter.GOFLAGS != "-mod=readonly" {
		t.Errorf("expected restored GOFLAGS '-mod=readonly', got %q", envAfter.GOFLAGS)
	}
}
