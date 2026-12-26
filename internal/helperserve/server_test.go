//go:build unix

package helperserve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperpolicy"
)

func TestServeRejectionTable(t *testing.T) {
	env := newServeEnv(t)
	srv := env.start(t)
	defer func() { _ = srv.Close() }()

	call := func(req Request) Response {
		t.Helper()
		conn, err := net.DialTimeout("unix", srv.SocketPath(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(append(body, '\n')); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var resp Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	t.Run("ping", func(t *testing.T) {
		resp := call(Request{V: 1, Op: OpPing})
		if !resp.OK || resp.Result != ResultPong {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("unknown op", func(t *testing.T) {
		resp := call(Request{V: 1, Op: "shell"})
		if resp.OK || resp.Result != ResultDenied || !strings.Contains(resp.Reason, "unknown") {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("wrong uid", func(t *testing.T) {
		env.setPeer(env.uid + 1)
		resp := call(Request{V: 1, Op: OpPing})
		env.setPeer(env.uid)
		if resp.OK || resp.Result != ResultDenied || !strings.Contains(resp.Reason, "uid") {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("package not allowlisted", func(t *testing.T) {
		resp := call(Request{
			V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"evil"},
		})
		if resp.OK || resp.Result != ResultDenied {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("system disabled", func(t *testing.T) {
		resp := call(Request{V: 1, Op: OpApplySystem})
		if resp.OK || resp.Result != ResultDenied || !strings.Contains(resp.Reason, "system") {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("out of window deferred", func(t *testing.T) {
		env.setNow(time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)) // monday noon; window is sun 02-04
		resp := call(Request{
			V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"},
		})
		if !resp.OK || resp.Result != ResultDeferred {
			t.Fatalf("%+v", resp)
		}
	})

	t.Run("apply tracked", func(t *testing.T) {
		env.setNow(time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC)) // sunday 03:00 UTC
		resp := call(Request{
			V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"},
		})
		if !resp.OK || resp.Result != ResultApplied {
			t.Fatalf("%+v", resp)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.ran) == 0 || env.ran[0][0] != "apt-get" {
			t.Fatalf("ran %v", env.ran)
		}
	})

	t.Run("lock contention", func(t *testing.T) {
		env.setNow(time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC))
		block := make(chan struct{})
		release := make(chan struct{})
		var started sync.Once
		env.runHook = func([]string) {
			started.Do(func() { close(block) })
			<-release
		}
		done := make(chan Response, 1)
		go func() {
			done <- call(Request{
				V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"},
			})
		}()
		<-block
		resp2 := call(Request{
			V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"},
		})
		close(release)
		first := <-done
		env.runHook = nil
		if resp2.Result != ResultDenied || !strings.Contains(resp2.Reason, "lock") {
			t.Fatalf("second %+v", resp2)
		}
		if !first.OK || first.Result != ResultApplied {
			t.Fatalf("first %+v", first)
		}
	})

	t.Run("audit log", func(t *testing.T) {
		raw, err := os.ReadFile(env.layout.Abs(env.layout.AuditLog))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"result":"denied"`) || !strings.Contains(string(raw), `"result":"deferred"`) {
			t.Fatalf("audit %s", raw)
		}
		if strings.Contains(string(raw), "password") || strings.Contains(string(raw), "SUDO") {
			t.Fatal("credential leak")
		}
	})
}

func TestPlanTrackedRejectsUnsafe(t *testing.T) {
	if _, err := planTracked("paru", []string{"x"}); err == nil {
		t.Fatal("paru must be rejected")
	}
	if _, err := planTracked("pacman", []string{"a;b"}); err == nil {
		t.Fatal("metachar must be rejected")
	}
}

func TestPlanSystem(t *testing.T) {
	look := func(name string) (string, error) {
		if name == "pacman" {
			return "/usr/bin/pacman", nil
		}
		return "", os.ErrNotExist
	}
	plans, err := planSystem("linux", look)
	if err != nil || len(plans) != 1 || plans[0][0] != "pacman" {
		t.Fatalf("%v %v", plans, err)
	}
}

type serveEnv struct {
	t        *testing.T
	root     string
	layout   helperinstall.Layout
	host     helperpolicy.Host
	uid      uint32
	gid      uint32
	peerUID  uint32
	now      time.Time
	mu       sync.Mutex
	ran      [][]string
	runHook  func([]string)
	lookPath func(string) (string, error)
	restarts int
}

func newServeEnv(t *testing.T) *serveEnv {
	t.Helper()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	layout, err := helperinstall.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = root
	// Keep the unix socket path short: Darwin sun_path is ~104 bytes.
	layout.RuntimeDir = "/r"
	layout.SocketName = "s"
	layout.AuditLog = "/l/a.jsonl"
	for _, dir := range []string{
		layout.PolicyDir, layout.RuntimeDir, filepath.Dir(layout.AuditLog),
		"/etc", "/run", "/var", "/var/log",
	} {
		p := layout.Abs(dir)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	policy := `{
  "schemaVersion": "1",
  "caller": {"uid": ` + itoa(uid) + `, "user": "tester"},
  "tracked": {"enabled": true, "managers": ["apt"], "packages": ["nginx"]},
  "system": {"enabled": false},
  "windows": [{"days": ["sun"], "start": "02:00", "end": "04:00", "timeZone": "UTC"}],
  "restart": {"mode": "none"}
}`
	policyPath := layout.Path(layout.PolicyDir, layout.PolicyFile)
	if err := os.WriteFile(policyPath, []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	host := helperpolicy.Host{
		OS:           "linux",
		MinCallerUID: 0,
		LookupUser:   func(string) (uint32, error) { return uid, nil },
		LookupUID:    func(uint32) (string, error) { return "tester", nil },
		LoadLocation: time.LoadLocation,
	}
	return &serveEnv{
		t: t, root: root, layout: layout, host: host,
		uid: uid, gid: gid, peerUID: uid,
		now: time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC),
	}
}

func (e *serveEnv) setPeer(uid uint32) {
	e.mu.Lock()
	e.peerUID = uid
	e.mu.Unlock()
}

func (e *serveEnv) setNow(now time.Time) {
	e.mu.Lock()
	e.now = now
	e.mu.Unlock()
}

func (e *serveEnv) start(t *testing.T) *Server {
	t.Helper()
	srv, _, _, _ := e.startCancelable(t)
	return srv
}

// startCancelable also returns the serve context, its stop, and a channel that
// closes when Serve returns.
func (e *serveEnv) startCancelable(t *testing.T) (*Server, context.Context, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	cfg := Config{
		Layout:     e.layout,
		Host:       e.host,
		TrustedUID: e.uid,
		TrustedGID: e.gid,
		PolicyPath: filepath.Join(e.layout.PolicyDir, e.layout.PolicyFile),
		Now: func() time.Time {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.now
		},
		PeerUID: func(*net.UnixConn) (uint32, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.peerUID, nil
		},
		LookPath: e.lookPath,
		Run: func(ctx context.Context, argv []string) error {
			e.mu.Lock()
			e.ran = append(e.ran, append([]string(nil), argv...))
			hook := e.runHook
			e.mu.Unlock()
			if hook != nil {
				hook(argv)
			}
			return nil
		},
		Restart: func(context.Context, string) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.restarts++
			return nil
		},
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(srv.SocketPath()); err == nil {
			return srv, ctx, cancel, done
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("socket not ready")
	return srv, ctx, cancel, done
}

func itoa(u uint32) string {
	b, _ := json.Marshal(u)
	return string(b)
}

func TestNewRejectsMissingPolicy(t *testing.T) {
	env := newServeEnv(t)
	_, err := New(Config{
		Layout:     env.layout,
		Host:       env.host,
		TrustedUID: env.uid,
		TrustedGID: env.gid,
		PolicyPath: "/no/such-genv-policy.json",
	})
	if err == nil {
		t.Fatal("expected missing policy to fail before listen")
	}
	if !strings.Contains(err.Error(), "policy") {
		t.Fatalf("err=%v", err)
	}
}
