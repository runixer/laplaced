//go:build !linux

package calc

import (
	"os"
	"os/exec"
)

// limitMemory is a no-op outside Linux: the kill deadline still bounds a
// runaway worker, and the bot's own memory is unaffected either way.
func limitMemory(int, uint64) error { return nil }

// workerCommand re-executes the running binary.
func workerCommand() (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(exe), nil
}
