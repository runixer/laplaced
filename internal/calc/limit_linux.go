//go:build linux

package calc

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

// limitMemory caps the worker's data segment. RLIMIT_DATA counts the Go
// heap (private writable mappings) but not Starlark's 4 GB read-only
// address reservation for small ints, which RLIMIT_AS would count.
func limitMemory(pid int, limit uint64) error {
	if limit == 0 {
		return nil
	}
	return unix.Prlimit(pid, unix.RLIMIT_DATA, &unix.Rlimit{Cur: limit, Max: limit}, nil)
}

// workerCommand re-executes the running binary. /proc/self/exe names it
// even if the file was replaced on disk after start (an upgrade in place).
func workerCommand() (*exec.Cmd, error) {
	return exec.Command("/proc/self/exe"), nil
}
