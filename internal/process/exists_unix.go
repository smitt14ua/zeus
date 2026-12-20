//go:build !windows

package process

import (
	"errors"
	"syscall"
)

// processExists reports whether a process with pid is running. A process we
// may not signal (EPERM: another user's) is reported as running.
func processExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
