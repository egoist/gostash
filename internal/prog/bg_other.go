//go:build !unix

package prog

import (
	"os"
	"os/exec"
)

func spawnBackgroundGC() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "gc", "--background")
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	_ = cmd.Start()
}
