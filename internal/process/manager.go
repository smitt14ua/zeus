package process

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrNotRunning is returned by Kill when the profile's PID file is stale: the
// process it names is gone. The stale file has been removed.
var ErrNotRunning = errors.New("process is not running")

// pidReuseSlack is how much later than its PID file's modification time a
// process may have started and still be the process that wrote it. The server
// writes the file after it starts, so a process that started clearly later is
// an unrelated one that reused the PID (typically after a reboot). The slack
// absorbs clock adjustments.
const pidReuseSlack = time.Minute

// pidFileAlive reports whether the process named by a PID file is still the
// one that wrote it: it exists, and it did not start after the file was written.
func pidFileAlive(pid int, written time.Time) bool {
	if !processExists(pid) {
		return false
	}
	if start, ok := processStartTime(pid); ok && start.After(written.Add(pidReuseSlack)) {
		return false
	}
	return true
}

type Entry struct {
	Name string
	PID  int
}

type Manager struct {
	HomeDir string
}

func (m Manager) runningDir() (string, error) {
	home := m.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(home, ".zeus", "running"), nil
}

// List returns the profiles that are running. A PID file whose process is
// gone (the server crashed or the machine went down without it cleaning up) is
// stale: List deletes it and leaves the profile out.
func (m Manager) List() ([]Entry, error) {
	dir, err := m.runningDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var processes []Entry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pid") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".pid")
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue // removed meanwhile, e.g. the server exited
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, fmt.Errorf("invalid PID in %s: %w", e.Name(), err)
		}
		if pid <= 0 {
			return nil, fmt.Errorf("invalid PID %d in %s", pid, e.Name())
		}
		if !pidFileAlive(pid, info.ModTime()) {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("removing stale PID file %s: %w", e.Name(), err)
			}
			continue
		}
		processes = append(processes, Entry{Name: name, PID: pid})
	}
	return processes, nil
}

// WaitReady polls until the server writes its PID file, then holds for stabilityWindow
// to confirm the process hasn't crashed immediately. directPID is the OS PID returned
// by Runner.Run; if it exits before the PID file appears the function fails fast.
// Returns the PID read from the file on success.
func (m Manager) WaitReady(name string, directPID int, pidTimeout, stabilityWindow time.Duration) (int, error) {
	dir, err := m.runningDir()
	if err != nil {
		return 0, err
	}
	pidFile := filepath.Join(dir, name+".pid")
	deadline := time.Now().Add(pidTimeout)

	for time.Now().Before(deadline) {
		// Fast-fail: if the launch process already exited and the PID file still isn't there, it crashed.
		if !processExists(directPID) {
			if _, statErr := os.Stat(pidFile); os.IsNotExist(statErr) {
				return 0, fmt.Errorf("profile %q: launch process exited before writing PID file", name)
			}
			// PID file exists even though the launcher exited (server may have forked) — fall through.
		}

		data, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil {
				return 0, fmt.Errorf("invalid PID in %s.pid: %w", name, parseErr)
			}
			if pid <= 0 {
				return 0, fmt.Errorf("invalid PID %d in %s.pid", pid, name)
			}
			// Stability window: confirm the process hasn't immediately exited.
			stableUntil := time.Now().Add(stabilityWindow)
			for time.Now().Before(stableUntil) {
				if !processExists(pid) {
					return 0, fmt.Errorf("profile %q: server process %d exited shortly after start", name, pid)
				}
				time.Sleep(200 * time.Millisecond)
			}
			return pid, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return 0, fmt.Errorf("profile %q did not write a PID file within %s", name, pidTimeout)
}

// WaitGone polls until the process with pid is gone and the pid file is deleted.
// Returns true if both conditions are met within timeout.
func (m Manager) WaitGone(pid int, name string, timeout time.Duration) bool {
	dir, err := m.runningDir()
	if err != nil {
		return false
	}
	pidFile := filepath.Join(dir, name+".pid")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, pidFileErr := os.Stat(pidFile)
		if os.IsNotExist(pidFileErr) && !processExists(pid) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func (m Manager) Kill(name string) error {
	dir, err := m.runningDir()
	if err != nil {
		return err
	}
	pidFile := filepath.Join(dir, name+".pid")
	info, err := os.Stat(pidFile)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return fmt.Errorf("invalid PID in %s.pid: %w", name, err)
	}
	if pid <= 0 {
		return fmt.Errorf("invalid PID %d in %s.pid", pid, name)
	}
	if !pidFileAlive(pid, info.ModTime()) {
		// Never kill a PID from a stale file: it may now belong to an unrelated process.
		if err := os.Remove(pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return fmt.Errorf("profile %q: PID %d: %w (removed stale PID file)", name, pid, ErrNotRunning)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil {
		return err
	}
	return os.Remove(pidFile)
}
