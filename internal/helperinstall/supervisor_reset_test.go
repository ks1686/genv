//go:build linux

package helperinstall

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// systemd answers reset-failed with an error once it has forgotten the unit.
func TestSystemdStop_unitAlreadyForgotten(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1\" = reset-failed ] && { echo not loaded >&2; exit 1; }\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewExecSupervisor("linux", root, uint32(os.Getuid()), uint32(os.Getgid()), 10*time.Second, "genv-updates-helper.service")
	if err := s.Disable(context.Background()); err != nil {
		t.Error(err)
	}
	if err := s.DeactivateAndForget(context.Background()); err != nil {
		t.Error(err)
	}
}
