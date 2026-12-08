//go:build unix

package resolver

import (
	"os"
	"os/exec"
	"strconv"
)

func processElevated() bool {
	return os.Geteuid() == 0
}

// ElevationIdentity is the euid printed by preflight. It does not probe sudo.
func ElevationIdentity() string {
	return strconv.Itoa(os.Geteuid())
}

func sudoNoninteractiveOK() bool {
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return false
	}
	return exec.Command(sudo, "-n", "true").Run() == nil
}
