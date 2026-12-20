package process

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func newManager(t *testing.T) Manager {
	t.Helper()
	return Manager{HomeDir: t.TempDir()}
}

func writeRunningDir(t *testing.T, m Manager) string {
	t.Helper()
	dir := filepath.Join(m.HomeDir, ".zeus", "running")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writePIDFile(t *testing.T, dir, name string, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".pid"), fmt.Appendf(nil, "%d", pid), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestManager_ListEmpty(t *testing.T) {
	m := newManager(t)

	entries, err := m.List()
	if err != nil {
		t.Fatalf("List on missing dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty, got %v", entries)
	}
}

func TestManager_List(t *testing.T) {
	m := newManager(t)
	dir := writeRunningDir(t, m)
	self := os.Getpid()
	child := startDummy(t).Process.Pid
	writePIDFile(t, dir, "server1", self)
	writePIDFile(t, dir, "server2", child)

	entries, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	byName := make(map[string]int, len(entries))
	for _, e := range entries {
		byName[e.Name] = e.PID
	}
	if byName["server1"] != self {
		t.Errorf("server1 PID mismatch: got %d", byName["server1"])
	}
	if byName["server2"] != child {
		t.Errorf("server2 PID mismatch: got %d", byName["server2"])
	}
}

func TestManager_Kill(t *testing.T) {
	m := newManager(t)
	dir := writeRunningDir(t, m)

	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dummy process: %v", err)
	}
	pid := cmd.Process.Pid
	writePIDFile(t, dir, "dummy", pid)

	if err := m.Kill("dummy"); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	pidFile := filepath.Join(dir, "dummy.pid")
	if _, err := os.Stat(pidFile); err == nil {
		t.Error("PID file should be removed after Kill")
	}

	if err := cmd.Wait(); err == nil {
		t.Error("expected process to be dead after Kill")
	}
}

func TestManager_KillMissing(t *testing.T) {
	m := newManager(t)
	writeRunningDir(t, m)

	if err := m.Kill("ghost"); err == nil {
		t.Fatal("expected error killing non-existent PID file")
	}
}

func TestManager_List_RejectsNonPositivePID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		m := newManager(t)
		dir := writeRunningDir(t, m)
		writePIDFile(t, dir, "bad", pid)

		_, err := m.List()
		if err == nil {
			t.Fatalf("List should reject PID %d", pid)
		}
	}
}

func TestManager_Kill_RejectsNonPositivePID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		m := newManager(t)
		dir := writeRunningDir(t, m)
		writePIDFile(t, dir, "bad", pid)

		if err := m.Kill("bad"); err == nil {
			t.Fatalf("Kill should reject PID %d", pid)
		}
	}
}

// startDummy starts a long-running process that is killed when the test ends.
func startDummy(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	if runtime.GOOS != "windows" {
		cmd = exec.Command("sleep", "30")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dummy process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// deadPID returns the PID of a process that has already exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("ping", "-n", "1", "127.0.0.1")
	if runtime.GOOS != "windows" {
		cmd = exec.Command("true")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("run short process: %v", err)
	}
	return cmd.Process.Pid
}

// A PID file left behind by a process that no longer exists (crash, power
// loss) is removed and the profile is not reported as running.
func TestManager_List_RemovesStalePIDFile(t *testing.T) {
	m := newManager(t)
	dir := writeRunningDir(t, m)
	writePIDFile(t, dir, "live", os.Getpid())
	writePIDFile(t, dir, "dead", deadPID(t))

	entries, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "live" {
		t.Errorf("entries = %v, want only live", entries)
	}
	if _, err := os.Stat(filepath.Join(dir, "dead.pid")); !os.IsNotExist(err) {
		t.Errorf("stale PID file still exists (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "live.pid")); err != nil {
		t.Errorf("live PID file: %v", err)
	}
}

// A PID file older than the process that now has its PID (the PID was reused,
// e.g. after a reboot) is stale too.
func TestManager_List_RemovesPIDFileOfReusedPID(t *testing.T) {
	if _, ok := processStartTime(os.Getpid()); !ok {
		t.Skip("process start time not available on this platform")
	}
	m := newManager(t)
	dir := writeRunningDir(t, m)
	writePIDFile(t, dir, "old", os.Getpid())
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "old.pid"), old, old); err != nil {
		t.Fatal(err)
	}

	entries, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("entries = %v, want none", entries)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.pid")); !os.IsNotExist(err) {
		t.Errorf("stale PID file still exists (stat err %v)", err)
	}
}

// Kill never signals the PID from a stale file: it removes the file and
// reports ErrNotRunning.
func TestManager_Kill_StalePIDFile(t *testing.T) {
	m := newManager(t)
	dir := writeRunningDir(t, m)
	writePIDFile(t, dir, "dead", deadPID(t))

	err := m.Kill("dead")
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Kill = %v, want ErrNotRunning", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dead.pid")); !os.IsNotExist(err) {
		t.Errorf("stale PID file still exists (stat err %v)", err)
	}
}

func TestProcessStartTime_Self(t *testing.T) {
	start, ok := processStartTime(os.Getpid())
	if !ok {
		t.Skip("process start time not available on this platform")
	}
	if age := time.Since(start); age < 0 || age > time.Hour {
		t.Errorf("own start time %s is %s ago", start, age)
	}
}
