package helperinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ks1686/genv/internal/securefs"
)

const supervisorTimeout = 15 * time.Second

// supervisorStopTimeout covers the unit's own stop timeout: the helper finishes
// a running package transaction before it exits.
const supervisorStopTimeout = 31 * time.Minute

const childPATH = "PATH=/usr/sbin:/usr/bin:/sbin:/bin"

// NewExecSupervisor returns the real systemd or launchd supervisor.
// root is "/" in production. timeout 0 uses the 15s default.
func NewExecSupervisor(goos, root string, uid, gid uint32, timeout time.Duration, label string) Supervisor {
	stopTimeout := timeout
	if timeout <= 0 {
		timeout, stopTimeout = supervisorTimeout, supervisorStopTimeout
	}
	kind := "systemd"
	if goos == "darwin" {
		kind = "launchd"
	}
	if root == "" {
		root = "/"
	}
	return &execSupervisor{kind: kind, root: root, uid: uid, gid: gid, timeout: timeout, stopTimeout: stopTimeout, label: label, goos: goos}
}

type execSupervisor struct {
	kind, root, label, goos string
	uid, gid                uint32
	timeout, stopTimeout    time.Duration
}

func (s *execSupervisor) Kind() string { return s.kind }

func (s *execSupervisor) candidates() []string {
	if s.goos == "darwin" || s.kind == "launchd" {
		return []string{"/bin/launchctl"}
	}
	return []string{"/usr/bin/systemctl", "/bin/systemctl"}
}

func (s *execSupervisor) pick() (string, error) {
	var missing []string
	for _, cand := range s.candidates() {
		candPath := cand
		if s.root != "" && s.root != "/" {
			candPath = strings.TrimPrefix(cand, "/")
		}
		h, err := securefs.VerifyChainFrom(s.root, candPath, securefs.Want{
			UID:  s.uid,
			GID:  s.gid,
			Kind: securefs.KindFile,
		})
		if err != nil {
			if os.IsNotExist(err) {
				missing = append(missing, cand)
				continue
			}
			return "", err
		}
		_ = h.Close()
		if s.root == "/" || s.root == "" {
			return cand, nil
		}
		return filepath.Join(s.root, strings.TrimPrefix(cand, "/")), nil
	}
	return "", fmt.Errorf("supervisor not found (%s)", strings.Join(missing, ", "))
}

func (s *execSupervisor) Available(ctx context.Context) error {
	if s.goos == "linux" {
		marker := "run/systemd/system"
		if s.root == "/" || s.root == "" {
			marker = "/run/systemd/system"
		} else {
			marker = filepath.Join(s.root, marker)
		}
		st, err := os.Stat(marker)
		if err != nil || !st.IsDir() {
			return fmt.Errorf("systemd is not running")
		}
	}
	_, err := s.pick()
	return err
}

func (s *execSupervisor) run(ctx context.Context, args ...string) ([]byte, error) {
	return s.runFor(ctx, s.timeout, args...)
}

func (s *execSupervisor) runFor(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	bin, err := s.pick()
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env = []string{childPATH}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err = cmd.Run()
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return buf.Bytes(), errSupervisorTimeout
	}
	if err != nil && buf.Len() > 0 {
		return buf.Bytes(), fmt.Errorf("%w: %s", err, strings.TrimSpace(buf.String()))
	}
	return buf.Bytes(), err
}

func (s *execSupervisor) ReloadUnits(ctx context.Context) error {
	if s.kind == "launchd" {
		return nil
	}
	_, err := s.run(ctx, "daemon-reload")
	return err
}

func (s *execSupervisor) DeactivateAndForget(ctx context.Context) error {
	if s.kind == "launchd" {
		// print exits non-zero when the job was never loaded. Do not read the text.
		_, err := s.run(ctx, "print", "system/"+s.label)
		if err != nil {
			if errors.Is(err, errSupervisorTimeout) {
				return err
			}
		} else if _, err := s.runFor(ctx, s.stopTimeout, "bootout", "system/"+s.label); err != nil {
			return err
		}
		// Clear the persistent enable override so a later reinstall stays Disabled
		// until an explicit enable (bootout alone leaves the override enabled).
		_, err = s.run(ctx, "disable", "system/"+s.label)
		if errors.Is(err, errSupervisorTimeout) {
			return err
		}
		return nil
	}
	// cat exits non-zero when the unit file does not exist.
	_, err := s.run(ctx, "cat", s.label)
	if err != nil {
		if errors.Is(err, errSupervisorTimeout) {
			return err
		}
		return nil
	}
	if _, err := s.runFor(ctx, s.stopTimeout, "disable", "--now", s.label); err != nil {
		return err
	}
	return s.resetFailed(ctx)
}

func (s *execSupervisor) Enable(ctx context.Context) error {
	if s.kind == "launchd" {
		if _, err := s.run(ctx, "enable", "system/"+s.label); err != nil {
			return err
		}
		// bootstrap fails when already loaded; print then kickstart in that case.
		out, err := s.run(ctx, "print", "system/"+s.label)
		if err != nil {
			if errors.Is(err, errSupervisorTimeout) {
				return err
			}
			plist := "/Library/LaunchDaemons/genv.updates-helper.plist"
			if _, err := s.run(ctx, "bootstrap", "system", plist); err != nil {
				return err
			}
			_, err = s.run(ctx, "kickstart", "system/"+s.label)
			return err
		}
		// Already loaded: do not kickstart -k (that kills a running job mid-upgrade).
		if strings.Contains(string(out), "state = running") {
			return nil
		}
		_, err = s.run(ctx, "kickstart", "system/"+s.label)
		return err
	}
	_, err := s.run(ctx, "enable", "--now", s.label)
	return err
}

func (s *execSupervisor) Disable(ctx context.Context) error {
	if s.kind == "launchd" {
		_, err := s.run(ctx, "print", "system/"+s.label)
		if err == nil {
			if _, err := s.runFor(ctx, s.stopTimeout, "bootout", "system/"+s.label); err != nil {
				return err
			}
		} else if errors.Is(err, errSupervisorTimeout) {
			return err
		}
		_, err = s.run(ctx, "disable", "system/"+s.label)
		return err
	}
	if _, err := s.runFor(ctx, s.stopTimeout, "disable", "--now", s.label); err != nil {
		return err
	}
	return s.resetFailed(ctx)
}

// resetFailed clears an earlier failure. systemd forgets a stopped and disabled
// unit at once and then reports it as not loaded, so only a timeout counts.
func (s *execSupervisor) resetFailed(ctx context.Context) error {
	if _, err := s.run(ctx, "reset-failed", s.label); errors.Is(err, errSupervisorTimeout) {
		return err
	}
	return nil
}

func (s *execSupervisor) Inspect(ctx context.Context) (SupervisorState, error) {
	var st SupervisorState
	if s.kind == "launchd" {
		out, err := s.run(ctx, "print", "system/"+s.label)
		if err != nil {
			if errors.Is(err, errSupervisorTimeout) {
				return st, err
			}
			return st, nil
		}
		st.Loaded = true
		st.Active = strings.Contains(string(out), "state = running")
		return st, nil
	}
	en, enErr := s.run(ctx, "is-enabled", s.label)
	if err := supervisorExit(enErr); err != nil {
		return st, err
	}
	ac, acErr := s.run(ctx, "is-active", s.label)
	if err := supervisorExit(acErr); err != nil {
		return st, err
	}
	st.Enabled = enErr == nil && strings.TrimSpace(string(en)) == "enabled"
	st.Active = acErr == nil && strings.TrimSpace(string(ac)) == "active"
	st.Loaded = st.Active || st.Enabled || enErr == nil
	return st, nil
}

// supervisorExit accepts the exit codes systemctl uses for a missing or
// inactive unit. Any other failure, including a timeout, is returned.
func supervisorExit(err error) error {
	if err == nil || errors.Is(err, errSupervisorTimeout) {
		return err
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		switch ee.ExitCode() {
		case 1, 3, 4:
			return nil
		}
	}
	return err
}

var errSupervisorTimeout = errors.New("supervisor timed out")
