//go:build windows

package runner

import (
	"os"
	"os/exec"
	"strconv"
)

func configureProcessTree(cmd *exec.Cmd) {
	// No extra setup needed; taskkill /T walks the process tree.
}

func killProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	// /T kills child processes; /F forces termination.
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run(); err == nil {
		return nil
	}
	return p.Kill()
}
