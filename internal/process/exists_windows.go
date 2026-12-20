//go:build windows

package process

import (
	"errors"
	"syscall"
	"time"
)

const (
	stillActive                    = 259    // STILL_ACTIVE
	processQueryLimitedInformation = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
)

// processExists reports whether a process with pid is running. A process we
// may not open (another user's, a protected one) is reported as running.
func processExists(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return true // cannot tell: assume running
	}
	return code == stillActive
}

// processStartTime returns when the process with pid was created; ok is false
// if that cannot be determined.
func processStartTime(pid int) (start time.Time, ok bool) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer syscall.CloseHandle(h)
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, creation.Nanoseconds()), true
}
