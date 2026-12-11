//go:build unix

package helperinstall

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRunEnableDisable(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)

	if code, _ := RunEnable(context.Background(), RunConfig{EUID: 1}); code != 4 {
		t.Fatalf("enable non-root %d", code)
	}
	if code, _ := RunDisable(context.Background(), RunConfig{EUID: 1}); code != 4 {
		t.Fatalf("disable non-root %d", code)
	}

	noSup := env.cfg
	noSup.Supervisor = nil
	if code, _ := RunEnable(context.Background(), noSup); code != 4 {
		t.Fatalf("enable no supervisor %d", code)
	}
	if code, _ := RunDisable(context.Background(), noSup); code != 4 {
		t.Fatalf("disable no supervisor %d", code)
	}

	var out, errBuf bytes.Buffer
	env.cfg.Stdout = &out
	env.cfg.Stderr = &errBuf
	code, rep := RunEnable(context.Background(), env.cfg)
	if code != 0 || rep.State != StateActive {
		t.Fatalf("enable %d %+v stderr=%s", code, rep, errBuf.String())
	}
	if !env.fake.Active {
		t.Fatal("supervisor not enabled")
	}
	out.Reset()
	errBuf.Reset()
	code, rep = RunDisable(context.Background(), env.cfg)
	if code != 0 || rep.State != StateInactive {
		t.Fatalf("disable %d %+v stderr=%s", code, rep, errBuf.String())
	}
	if env.fake.Active {
		t.Fatal("supervisor still active")
	}
}

type errSup struct {
	fakeSup
	availErr   error
	enableErr  error
	disableErr error
}

func (e *errSup) Available(ctx context.Context) error {
	if e.availErr != nil {
		return e.availErr
	}
	return e.fakeSup.Available(ctx)
}
func (e *errSup) Enable(ctx context.Context) error {
	if e.enableErr != nil {
		return e.enableErr
	}
	return e.fakeSup.Enable(ctx)
}
func (e *errSup) Disable(ctx context.Context) error {
	if e.disableErr != nil {
		return e.disableErr
	}
	return e.fakeSup.Disable(ctx)
}

func TestRunEnableDisableErrors(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	sup := &errSup{availErr: errors.New("no systemd")}
	env.cfg.Supervisor = sup
	if code, _ := RunEnable(context.Background(), env.cfg); code != 4 {
		t.Fatalf("avail err %d", code)
	}
	sup.availErr = nil
	sup.enableErr = errors.New("enable failed")
	if code, _ := RunEnable(context.Background(), env.cfg); code != 4 {
		t.Fatalf("enable err %d", code)
	}
	sup.enableErr = nil
	sup.disableErr = errors.New("disable failed")
	if code, _ := RunDisable(context.Background(), env.cfg); code != 4 {
		t.Fatalf("disable err %d", code)
	}
}

func TestExecSupervisorEnableDisable(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	for _, p := range []string{"usr/bin", "bin", "run/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	mode := filepath.Join(dir, "mode")
	if err := os.WriteFile(mode, []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "usr/bin/systemctl")
	buildModeStub(t, stub, mode)
	for _, name := range []string{"bin/systemctl", "bin/launchctl"} {
		dst := filepath.Join(dir, name)
		in, err := os.ReadFile(stub)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, in, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Chmod(dst, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	sys := NewExecSupervisor("linux", dir, uid, gid, time.Second, "genv-updates-helper.service").(*execSupervisor)
	if err := sys.Enable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sys.Disable(ctx); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(mode, []byte("running\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	launch := NewExecSupervisor("darwin", dir, uid, gid, time.Second, "genv.updates-helper").(*execSupervisor)
	if err := launch.Enable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := launch.Disable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mode, []byte("missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := launch.Enable(ctx); err == nil {
		t.Fatal("launch enable without unit should fail bootstrap")
	}
}
