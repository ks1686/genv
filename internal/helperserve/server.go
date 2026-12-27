//go:build unix

package helperserve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/securefs"
)

const (
	maxRequestBytes    = 64 << 10
	maxConcurrentConns = 16
	// Peers that are not the policy caller get their own few slots and a short
	// deadline, so they can never use up the caller's slots.
	maxUntrustedConns     = 4
	untrustedReadDeadline = 2 * time.Second
	updateLockName        = helperinstall.UpdateLockName
	serveLockName         = helperinstall.ServeLockName
	socketMode            = 0o666
	readDeadline          = 60 * time.Second
	writeDeadline         = 30 * time.Second
)

// refusalDelay slows down requests that change nothing. Tests set it to 0.
var refusalDelay = time.Second

// Config is the serve process configuration. Tests inject Layout.Root and fakes.
type Config struct {
	Layout     helperinstall.Layout
	Host       helperpolicy.Host
	TrustedUID uint32
	TrustedGID uint32
	PolicyPath string
	Now        func() time.Time
	LookPath   func(string) (string, error)
	Run        func(ctx context.Context, argv []string) error
	Restart    func(ctx context.Context, unit string) error
	PeerUID    func(conn *net.UnixConn) (uint32, error)
	Listen     func(network, address string) (net.Listener, error)
}

// Server is the long-running privileged helper.
type Server struct {
	cfg       Config
	ln        net.Listener
	socket    string
	serveLock *securefs.Lock
}

// ListenAndServe binds the unix socket and serves until ctx is cancelled.
func ListenAndServe(ctx context.Context, cfg Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return s.Serve(ctx)
}

// New prepares the runtime directory and binds the socket.
func New(cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.LookPath == nil {
		cfg.LookPath = exec.LookPath
	}
	if cfg.Run == nil {
		cfg.Run = defaultRun
	}
	if cfg.Restart == nil {
		cfg.Restart = defaultRestart(cfg.Layout.OS)
	}
	if cfg.PeerUID == nil {
		cfg.PeerUID = peerUID
	}
	if cfg.Listen == nil {
		cfg.Listen = net.Listen
	}
	if cfg.PolicyPath == "" {
		// Production-style absolute path; Layout.Rel maps it under Root in tests.
		cfg.PolicyPath = filepath.Join(cfg.Layout.PolicyDir, cfg.Layout.PolicyFile)
	}
	// Fail closed before binding: a missing/unreadable policy must not leave a
	// listening socket that accepts then denies forever (and must not hang CI
	// when someone invokes serve with a bad --policy as root).
	if _, err := loadPolicyConfig(cfg); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}

	rt, _, err := securefs.EnsureDir(cfg.Layout.FSRoot(), cfg.Layout.Rel(cfg.Layout.RuntimeDir), securefs.Want{
		UID: cfg.TrustedUID, GID: cfg.TrustedGID, Mode: 0o755, Kind: securefs.KindDir, ExactMode: true, ExactGID: true,
	})
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	lock, err := securefs.AcquireLock(rt, serveLockName, cfg.TrustedUID)
	_ = rt.Close()
	if err != nil {
		if errors.Is(err, securefs.ErrLockHeld) {
			return nil, fmt.Errorf("another helper serve is already running")
		}
		return nil, fmt.Errorf("serve lock: %w", err)
	}

	sock := cfg.Layout.Path(cfg.Layout.RuntimeDir, cfg.Layout.SocketName)
	_ = os.Remove(sock)

	ln, err := cfg.Listen("unix", sock)
	if err != nil {
		_ = lock.Release(false)
		return nil, err
	}
	if err := os.Chmod(sock, socketMode); err != nil {
		_ = ln.Close()
		_ = os.Remove(sock)
		_ = lock.Release(false)
		return nil, err
	}
	return &Server{cfg: cfg, ln: ln, socket: sock, serveLock: lock}, nil
}

// Serve accepts connections until ctx is done. It then waits for handlers, so
// stopping the helper never interrupts a running package transaction.
func (s *Server) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = s.ln.Close()
	}()
	// Socket mode is world-writable (peercred is the auth gate). Cap in-flight
	// handlers so an unauthenticated local user cannot fan out unbounded
	// root-daemon goroutines / read buffers.
	trusted := make(chan struct{}, maxConcurrentConns)
	untrusted := make(chan struct{}, maxUntrustedConns)
	var handlers sync.WaitGroup
	defer handlers.Wait()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			_ = conn.Close()
			continue
		}
		// This only picks the slot pool. dispatch checks the peer again
		// against a freshly loaded policy before it does anything.
		sem, deadline := untrusted, untrustedReadDeadline
		if s.peerIsCaller(uc) {
			sem, deadline = trusted, readDeadline
		}
		select {
		case sem <- struct{}{}:
			handlers.Add(1)
			go func(c *net.UnixConn) {
				defer handlers.Done()
				defer func() { <-sem }()
				s.handle(ctx, c, deadline)
			}(uc)
		default:
			_ = uc.Close()
		}
	}
}

// Close releases the listener and removes the socket path.
func (s *Server) Close() error {
	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	if s.socket != "" {
		_ = os.Remove(s.socket)
	}
	if s.serveLock != nil {
		_ = s.serveLock.Release(false)
		s.serveLock = nil
	}
	return err
}

// SocketPath returns the bound socket path.
func (s *Server) SocketPath() string { return s.socket }

// peerIsCaller reports whether the connected uid is the policy's caller.
func (s *Server) peerIsCaller(conn *net.UnixConn) bool {
	uid, err := s.cfg.PeerUID(conn)
	if err != nil {
		return false
	}
	pol, err := s.loadPolicy()
	return err == nil && uid == pol.Policy().Caller.UID
}

func (s *Server) handle(ctx context.Context, conn *net.UnixConn, deadline time.Duration) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(deadline))
	// A connection that has not sent its request must not delay a stop.
	stopReading := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stopReading()

	// Read the framed request before peercred deny/close. Clients Write then
	// Read; answering peercred failure before draining the line races the
	// client's Write against our Close (EPIPE / broken pipe under -race).
	limited := &io.LimitedReader{R: conn, N: int64(maxRequestBytes) + 1}
	raw, err := bufio.NewReaderSize(limited, maxRequestBytes+1).ReadBytes('\n')
	if len(raw) > maxRequestBytes || (len(raw) > 0 && raw[len(raw)-1] != '\n' && limited.N == 0) {
		_ = writeResponse(conn, Response{V: ProtocolVersion, OK: false, Result: ResultDenied, Reason: "invalid request"})
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		_ = writeResponse(conn, Response{V: ProtocolVersion, OK: false, Result: ResultFailed, Reason: "read failed"})
		return
	}
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || len(raw) > maxRequestBytes {
		_ = writeResponse(conn, Response{V: ProtocolVersion, OK: false, Result: ResultDenied, Reason: "invalid request"})
		return
	}
	req, err := decodeRequest(raw)
	if err != nil {
		_ = writeResponse(conn, Response{V: ProtocolVersion, OK: false, Result: ResultDenied, Reason: capReason(err.Error())})
		return
	}

	uid, err := s.cfg.PeerUID(conn)
	if err != nil {
		_ = writeResponse(conn, Response{V: ProtocolVersion, OK: false, Result: ResultDenied, Reason: "peer credentials unavailable"})
		return
	}

	// Clear the framing deadline so long package upgrades are not cut off.
	_ = conn.SetDeadline(time.Time{})
	resp := s.dispatch(ctx, uid, req)
	if !resp.OK || resp.Result == ResultDeferred {
		// Such requests cost nothing but add a line to the audit log, so a
		// caller must not be able to send them quickly.
		select {
		case <-ctx.Done():
		case <-time.After(refusalDelay):
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeDeadline))
	_ = writeResponse(conn, resp)
}

func writeResponse(w io.Writer, resp Response) error {
	if resp.V == 0 {
		resp.V = ProtocolVersion
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func capReason(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

func defaultRun(ctx context.Context, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("empty argv")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Do not use CommandContext: cancelling the serve context must not
	// SIGKILL apt/dpkg/pacman/dnf mid-transaction.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C",
		// Nobody can answer a question here. Which services restart is up to
		// the policy and the packages, not to needrestart.
		"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=l",
	}
	// Its own process group: a signal to the helper must not reach it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		// Omit subprocess stdout/stderr: it may contain repository credentials.
		return fmt.Errorf("%s failed", argv[0])
	}
	return nil
}

func defaultRestart(goos string) func(context.Context, string) error {
	return func(ctx context.Context, unit string) error {
		if err := safeService(unit); err != nil {
			return err
		}
		var argv []string
		if goos == "darwin" {
			argv = []string{"launchctl", "kickstart", "-k", "system/" + unit}
		} else {
			argv = []string{"systemctl", "restart", unit}
		}
		return defaultRun(ctx, argv)
	}
}

func (s *Server) loadPolicy() (helperpolicy.Validated, error) {
	return loadPolicyConfig(s.cfg)
}

func loadPolicyConfig(cfg Config) (helperpolicy.Validated, error) {
	want := securefs.Want{
		UID: cfg.TrustedUID, GID: cfg.TrustedGID, Mode: 0o644,
		Kind: securefs.KindFile, ExactMode: true, ExactGID: true,
	}
	rel := cfg.Layout.Rel(cfg.PolicyPath)
	data, err := securefs.ReadFileVerifiedFrom(cfg.Layout.FSRoot(), rel, want, helperpolicy.MaxPolicyBytes)
	if err != nil {
		return helperpolicy.Validated{}, err
	}
	pol, issues := helperpolicy.Load(data, cfg.Host)
	if len(issues) > 0 {
		return helperpolicy.Validated{}, fmt.Errorf("%s: %s", issues[0].Field, issues[0].Message)
	}
	return pol, nil
}

func (s *Server) holdUpdateLock() (*securefs.Lock, error) {
	dir, err := securefs.OpenDir(s.cfg.Layout.FSRoot(), s.cfg.Layout.Rel(s.cfg.Layout.RuntimeDir), securefs.Want{
		UID: s.cfg.TrustedUID, GID: s.cfg.TrustedGID, Mode: 0o755, Kind: securefs.KindDir,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return securefs.AcquireLock(dir, updateLockName, s.cfg.TrustedUID)
}
