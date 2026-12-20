//go:build !linux && !windows

package process

import "time"

// processStartTime is not implemented on this platform: ok is always false,
// so only process existence is checked.
func processStartTime(pid int) (start time.Time, ok bool) {
	return time.Time{}, false
}
