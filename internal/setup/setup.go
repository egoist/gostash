package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/egoist/gostash/internal/config"
)

const stateFileName = "install-state.json"

// InstallState records the user's original Go environment settings before installing gostash.
type InstallState struct {
	PrevGOCACHEPROG string `json:"prev_gocacheprog"`
	PrevGOFLAGS     string `json:"prev_goflags"`
	ManagedTrimpath bool   `json:"managed_trimpath"`
	ProgValue       string `json:"prog_value"`
}

// GoEnvStatus captures the active Go env settings relevant to gostash.
type GoEnvStatus struct {
	GOCACHEPROG string `json:"GOCACHEPROG"`
	GOFLAGS     string `json:"GOFLAGS"`
	GOMODCACHE  string `json:"GOMODCACHE"`
	GOCACHE     string `json:"GOCACHE"`
}

// InstallOptions controls how gostash wires itself into `go env`.
type InstallOptions struct {
	// Executable overrides the path to the gostash binary (defaults to os.Executable).
	Executable string
	// Trimpath enables `-trimpath` in GOFLAGS so git worktrees share local package builds.
	Trimpath bool
	// StateDir overrides where install-state.json is saved (defaults to DefaultConfigDir).
	StateDir string
}

// InstallResult describes the settings applied by Install.
type InstallResult struct {
	GOCACHEPROG string
	GOFLAGS     string
	TrimpathSet bool
}

// CurrentGoEnv queries `go env -json` for relevant variables.
func CurrentGoEnv() (*GoEnvStatus, error) {
	out, err := exec.Command("go", "env", "-json", "GOCACHEPROG", "GOFLAGS", "GOMODCACHE", "GOCACHE").Output()
	if err != nil {
		return nil, fmt.Errorf("run go env: %w", err)
	}
	var st GoEnvStatus
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, fmt.Errorf("parse go env json: %w", err)
	}
	return &st, nil
}

// Install configures `go env` to use gostash as GOCACHEPROG and optionally adds -trimpath to GOFLAGS.
func Install(opts InstallOptions) (*InstallResult, error) {
	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("locate gostash executable: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
	}
	exe, err := filepath.Abs(exe)
	if err != nil {
		return nil, err
	}

	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir, err = config.DefaultConfigDir()
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}

	env, err := CurrentGoEnv()
	if err != nil {
		return nil, err
	}

	statePath := filepath.Join(stateDir, stateFileName)
	// Only capture original backup if not already installed, so re-running install keeps original values.
	var state InstallState
	if existing, err := readState(statePath); err == nil {
		state = *existing
	} else {
		state = InstallState{
			PrevGOCACHEPROG: env.GOCACHEPROG,
			PrevGOFLAGS:     env.GOFLAGS,
		}
	}

	progVal := formatProgValue(exe)
	if err := goEnvWrite("GOCACHEPROG", progVal); err != nil {
		return nil, err
	}
	state.ProgValue = progVal

	newFlags := env.GOFLAGS
	trimSet := false
	if opts.Trimpath {
		updated, added := ensureFlag(env.GOFLAGS, "-trimpath")
		if added {
			if err := goEnvWrite("GOFLAGS", updated); err != nil {
				return nil, err
			}
			newFlags = updated
		}
		trimSet = true
		state.ManagedTrimpath = true
	}

	if err := writeState(statePath, &state); err != nil {
		return nil, err
	}

	return &InstallResult{
		GOCACHEPROG: progVal,
		GOFLAGS:     newFlags,
		TrimpathSet: trimSet,
	}, nil
}

// Uninstall restores Go's GOCACHEPROG and GOFLAGS to their pre-install values.
func Uninstall(stateDir string) error {
	if stateDir == "" {
		var err error
		stateDir, err = config.DefaultConfigDir()
		if err != nil {
			return err
		}
	}
	statePath := filepath.Join(stateDir, stateFileName)
	state, err := readState(statePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// No state file: best-effort cleanup.
		if err := goEnvUnset("GOCACHEPROG"); err != nil {
			return err
		}
		if env, err := CurrentGoEnv(); err == nil {
			if cleaned, removed := removeFlag(env.GOFLAGS, "-trimpath"); removed {
				if cleaned == "" {
					_ = goEnvUnset("GOFLAGS")
				} else {
					_ = goEnvWrite("GOFLAGS", cleaned)
				}
			}
		}
		return nil
	}

	if state.PrevGOCACHEPROG == "" {
		if err := goEnvUnset("GOCACHEPROG"); err != nil {
			return err
		}
	} else {
		if err := goEnvWrite("GOCACHEPROG", state.PrevGOCACHEPROG); err != nil {
			return err
		}
	}

	if state.ManagedTrimpath {
		if state.PrevGOFLAGS == "" {
			if err := goEnvUnset("GOFLAGS"); err != nil {
				return err
			}
		} else {
			if err := goEnvWrite("GOFLAGS", state.PrevGOFLAGS); err != nil {
				return err
			}
		}
	}

	_ = os.Remove(statePath)
	return nil
}

// HasTrimpath reports whether GOFLAGS includes -trimpath.
func HasTrimpath(goflags string) bool {
	for _, tok := range strings.Fields(goflags) {
		if tok == "-trimpath" || tok == "--trimpath" || tok == "-trimpath=true" {
			return true
		}
	}
	return false
}

// IsActiveProg reports whether GOCACHEPROG appears to invoke gostash.
func IsActiveProg(prog string) bool {
	return strings.Contains(strings.ToLower(prog), "gostash")
}

func formatProgValue(exe string) string {
	if strings.ContainsAny(exe, " \t'\"") {
		quoted := strings.ReplaceAll(exe, `'`, `'\''`)
		return "'" + quoted + "' prog"
	}
	return exe + " prog"
}

func ensureFlag(flags, flag string) (string, bool) {
	fields := strings.Fields(flags)
	for _, f := range fields {
		if f == flag || f == "-"+flag || f == flag+"=true" {
			return flags, false
		}
	}
	fields = append(fields, flag)
	return strings.Join(fields, " "), true
}

func removeFlag(flags, flag string) (string, bool) {
	fields := strings.Fields(flags)
	out := make([]string, 0, len(fields))
	removed := false
	for _, f := range fields {
		if f == flag || f == "-"+flag || f == flag+"=true" {
			removed = true
			continue
		}
		out = append(out, f)
	}
	return strings.Join(out, " "), removed
}

func goEnvWrite(key, val string) error {
	cmd := exec.Command("go", "env", "-w", key+"="+val)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go env -w %s: %w (%s)", key, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func goEnvUnset(key string) error {
	cmd := exec.Command("go", "env", "-u", key)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go env -u %s: %w (%s)", key, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func readState(path string) (*InstallState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st InstallState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func writeState(path string, st *InstallState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
