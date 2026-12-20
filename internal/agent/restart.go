package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// ErrRestartRequested is returned by a command handler to signal that the agent
// should restart itself after sending a success result to the panel.
var ErrRestartRequested = errors.New("agent restart requested")

// ExitCodeRestart is the exit code of a supervised agent (Client.Supervised)
// that has updated its binary and wants its supervisor to start it again.
const ExitCodeRestart = 75

// restartSelf is called after a successful self-update. go-selfupdate has
// already replaced the binary on disk, so a new process runs the new version.
//
// Unsupervised, it spawns a new process from the current executable with the
// same arguments and exits. Supervised, it only exits with ExitCodeRestart and
// leaves starting the new version to the supervisor, so the supervisor never
// sees two agents at once.
func restartSelf(supervised bool) {
	if supervised {
		fmt.Printf("zeus agent: updated; exiting with code %d for the supervisor to restart\n", ExitCodeRestart)
		os.Exit(ExitCodeRestart)
	}
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
