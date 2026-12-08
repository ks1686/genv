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

const childPATH = "PATH=/usr/sbin:/usr/bin:/sbin:/bin"

// NewExecSupervisor returns the real systemd or launchd supervisor.
// root is "/" in production. timeout 0 uses the 15s default.
func NewExecSupervisor(goos, root string, uid, gid uint32, timeout time.Duration, label string) Supervisor {
	if timeout <= 0 {
		timeout = supervisorTimeout
	}
	kind := "systemd"
	if goos == "darwin" {
		kind = "launchd"
	}
	if root == "" {
		root = "/"
	}
	return &execSupervisor{kind: kind, root: root, uid: uid, gid: gid, timeout: timeout, label: label, goos: goos}
}

type execSupervisor struct {
	kind, root, label, goos string
	uid, gid                uint32
	timeout                 time.Duration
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
	bin, err := s.pick()
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env = []string{childPATH}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err = cmd.Run()
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return buf.Bytes(), fmt.Errorf("supervisor timed out")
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
		_, err := s.run(ctx, "bootout", "system/"+s.label)
		if err != nil && !tolerated(err) {
			return err
		}
		return nil
	}
	if _, err := s.run(ctx, "disable", "--now", s.label); err != nil && !tolerated(err) {
		return err
	}
	_, err := s.run(ctx, "reset-failed", s.label)
	if err != nil && !tolerated(err) {
		return err
	}
	return nil
}

func (s *execSupervisor) Inspect(ctx context.Context) (SupervisorState, error) {
	var st SupervisorState
	if s.kind == "launchd" {
		out, err := s.run(ctx, "print", "system/"+s.label)
		active, fatal := supervisorActive(out, err)
		if fatal != nil {
			return st, fatal
		}
		st.Active = active
		st.Loaded = active || !supervisorAbsent(out, err)
		return st, nil
	}
	en, enErr := s.run(ctx, "is-enabled", s.label)
	if _, fatal := supervisorActive(en, enErr); fatal != nil {
		return st, fatal
	}
	ac, acErr := s.run(ctx, "is-active", s.label)
	active, fatal := supervisorActive(ac, acErr)
	if fatal != nil {
		return st, fatal
	}
	st.Enabled = strings.TrimSpace(string(en)) == "enabled"
	st.Active = active
	st.Loaded = st.Active || st.Enabled
	return st, nil
}

func supervisorActive(out []byte, err error) (bool, error) {
	text := strings.ToLower(string(out))
	if strings.Contains(text, "state = running") || strings.TrimSpace(text) == "active" {
		return true, nil
	}
	if err == nil || supervisorAbsent(out, err) {
		return false, nil
	}
	return false, err
}

func supervisorAbsent(out []byte, err error) bool {
	blob := strings.ToLower(string(out))
	if err != nil {
		blob += " " + strings.ToLower(err.Error())
	}
	for _, s := range []string{"inactive", "disabled", "not-found", "not found", "unknown", "failed", "no such", "could not find", "could not be found"} {
		if strings.Contains(blob, s) {
			return true
		}
	}
	return false
}

func tolerated(err error) bool {
	if err == nil {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "no such") || strings.Contains(msg, "not loaded")
}
