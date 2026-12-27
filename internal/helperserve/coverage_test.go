//go:build unix

package helperserve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ks1686/genv/internal/helperpolicy"
	"golang.org/x/sys/unix"
	"slices"
)

func TestProtocolDecodeAndCap(t *testing.T) {
	if _, err := decodeRequest([]byte(`{"v":1,"op":"ping","hooks":[]}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	long := strings.Repeat("x", 80)
	if got := errUnknownField(long).Error(); !strings.Contains(got, "unknown field") || len(got) > 80 {
		t.Fatalf("cap: %q", got)
	}
	if got := capReason(strings.Repeat("a", 250)); len(got) != 200 {
		t.Fatalf("capReason len %d", len(got))
	}
	if err := safeService("nginx.service"); err != nil {
		t.Fatal(err)
	}
	if err := safeService("../x"); err == nil {
		t.Fatal("unsafe service")
	}
	if err := safePkg(""); err == nil {
		t.Fatal("empty pkg")
	}
}

func TestPlanSystemVariants(t *testing.T) {
	look := func(want string) func(string) (string, error) {
		return func(name string) (string, error) {
			if name == want {
				return "/bin/" + want, nil
			}
			return "", os.ErrNotExist
		}
	}
	if p, err := planSystem("darwin", look("softwareupdate")); err != nil || p[0][0] != "softwareupdate" {
		t.Fatalf("darwin %v %v", p, err)
	}
	if p, err := planSystem("linux", look("apt-get")); err != nil || len(p) != 2 {
		t.Fatalf("apt %v %v", p, err)
	}
	if p, err := planSystem("linux", look("dnf")); err != nil || p[0][0] != "dnf" {
		t.Fatalf("dnf %v %v", p, err)
	}
	if _, err := planSystem("linux", look("missing")); err == nil {
		t.Fatal("expected miss")
	}
	if _, err := planSystem("windows", look("pacman")); err == nil {
		t.Fatal("windows")
	}
	if p, err := planTracked("apt", []string{"curl"}); err != nil || len(p) != 2 || p[0][0] != "apt-get" || p[0][1] != "update" || !slices.Contains(p[1], "Dpkg::Options::=--force-confold") || p[1][len(p[1])-1] != "curl" {
		t.Fatalf("apt tracked %v %v", p, err)
	}
	if p, err := planSystem("linux", func(name string) (string, error) {
		if name == "pacman" || name == "apt-get" {
			return "/bin/" + name, nil
		}
		return "", os.ErrNotExist
	}); err != nil || p[0][0] != "apt-get" {
		t.Fatalf("apt preferred over pacman %v %v", p, err)
	}
	if p, err := planTracked("dnf", []string{"curl"}); err != nil || p[0][0] != "dnf" {
		t.Fatalf("dnf tracked %v %v", p, err)
	}
}

func TestDefaultRunAndRestart(t *testing.T) {
	if err := defaultRun(context.Background(), nil); err == nil {
		t.Fatal("empty argv")
	}
	if err := defaultRun(context.Background(), []string{"true"}); err != nil {
		t.Fatal(err)
	}
	rst := defaultRestart("linux")
	if err := rst(context.Background(), "a;b"); err == nil {
		t.Fatal("unsafe unit")
	}
	rstD := defaultRestart("darwin")
	if err := rstD(context.Background(), "a;b"); err == nil {
		t.Fatal("unsafe label")
	}
}

func TestApplySystemAndStatus(t *testing.T) {
	env := newServeEnv(t)
	writeSystemPolicy(t, env)
	env.lookPath = func(name string) (string, error) {
		if name == "pacman" {
			return "/usr/bin/pacman", nil
		}
		return "", os.ErrNotExist
	}
	env.setNow(time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC))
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

	resp := call(Request{V: 1, Op: OpStatus})
	if !resp.OK || resp.Result != ResultApplied || len(resp.Detail) == 0 {
		t.Fatalf("status %+v", resp)
	}
	resp = call(Request{V: 99, Op: OpPing})
	if resp.OK || resp.Result != ResultDenied {
		t.Fatalf("bad version %+v", resp)
	}
	resp = call(Request{V: 1, Op: OpApplySystem})
	if !resp.OK || resp.Result != ResultApplied {
		t.Fatalf("apply-system %+v", resp)
	}
	env.setNow(time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	resp = call(Request{V: 1, Op: OpApplySystem})
	if !resp.OK || resp.Result != ResultDeferred {
		t.Fatalf("deferred system %+v", resp)
	}
}

func TestListenAndServeCancel(t *testing.T) {
	env := newServeEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ListenAndServe(ctx, Config{
			Layout:     env.layout,
			Host:       env.host,
			TrustedUID: env.uid,
			TrustedGID: env.gid,
			PolicyPath: filepath.Join(env.layout.PolicyDir, env.layout.PolicyFile),
			PeerUID:    func(*net.UnixConn) (uint32, error) { return env.uid, nil },
			Run:        func(context.Context, []string) error { return nil },
		})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListenAndServe did not return")
	}
}

func TestPeerUIDSocketpair(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	f0 := os.NewFile(uintptr(fds[0]), "a")
	f1 := os.NewFile(uintptr(fds[1]), "b")
	defer func() { _ = f0.Close(); _ = f1.Close() }()
	c0, err := net.FileConn(f0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c0.Close() }()
	uc, ok := c0.(*net.UnixConn)
	if !ok {
		t.Fatal("not unix")
	}
	uid, err := peerUID(uc)
	if err != nil {
		t.Fatal(err)
	}
	if uid != uint32(os.Getuid()) {
		t.Fatalf("uid %d", uid)
	}
}

func waitSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("socket not ready: %s", path)
}

func dialCall(t *testing.T, sock string, req Request) Response {
	t.Helper()
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var r Response
	if err := json.Unmarshal(line, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestHandleAndMutatingEdges(t *testing.T) {
	env := newServeEnv(t)
	srv := env.start(t)
	defer func() { _ = srv.Close() }()

	bad := func(payload string) Response {
		t.Helper()
		c, err := net.DialTimeout("unix", srv.SocketPath(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(c).ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var r Response
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := bad("\n"); r.OK || r.Result != ResultDenied {
		t.Fatalf("empty %+v", r)
	}
	if r := bad("{not-json}\n"); r.OK || r.Result != ResultDenied {
		t.Fatalf("bad json %+v", r)
	}

	peerEnv := newServeEnv(t)
	peerSrv, err := New(Config{
		Layout:     peerEnv.layout,
		Host:       peerEnv.host,
		TrustedUID: peerEnv.uid,
		TrustedGID: peerEnv.gid,
		PolicyPath: filepath.Join(peerEnv.layout.PolicyDir, peerEnv.layout.PolicyFile),
		Now:        func() time.Time { return peerEnv.now },
		PeerUID:    func(*net.UnixConn) (uint32, error) { return 0, fmt.Errorf("no creds") },
		Run:        func(context.Context, []string) error { return nil },
		Restart:    func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peerSrv.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = peerSrv.Serve(ctx) }()
	waitSocket(t, peerSrv.SocketPath())
	c, err := net.DialTimeout("unix", peerSrv.SocketPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte(`{"v":1,"op":"ping"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	_ = c.Close()
	if err != nil {
		t.Fatal(err)
	}
	var peerResp Response
	if err := json.Unmarshal(line, &peerResp); err != nil || peerResp.OK || peerResp.Result != ResultDenied {
		t.Fatalf("peer fail %+v %v", peerResp, err)
	}

	sysEnv := newServeEnv(t)
	writeSystemPolicy(t, sysEnv)
	failRun := true
	sysSrv, err := New(Config{
		Layout:     sysEnv.layout,
		Host:       sysEnv.host,
		TrustedUID: sysEnv.uid,
		TrustedGID: sysEnv.gid,
		PolicyPath: filepath.Join(sysEnv.layout.PolicyDir, sysEnv.layout.PolicyFile),
		Now:        func() time.Time { return time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC) },
		LookPath: func(name string) (string, error) {
			if name == "pacman" {
				return "/usr/bin/pacman", nil
			}
			return "", os.ErrNotExist
		},
		PeerUID: func(*net.UnixConn) (uint32, error) { return sysEnv.uid, nil },
		Run: func(context.Context, []string) error {
			if failRun {
				return errors.New("pacman failed: boom")
			}
			return nil
		},
		Restart: func(context.Context, string) error { return errors.New("restart failed") },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sysSrv.Close() }()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go func() { _ = sysSrv.Serve(ctx2) }()
	waitSocket(t, sysSrv.SocketPath())
	r := dialCall(t, sysSrv.SocketPath(), Request{V: 1, Op: OpApplySystem})
	if r.OK || r.Result != ResultFailed {
		t.Fatalf("run fail %+v", r)
	}
	failRun = false
	r = dialCall(t, sysSrv.SocketPath(), Request{V: 1, Op: OpApplySystem})
	if r.OK || r.Result != ResultFailed || !strings.Contains(r.Reason, "restart") {
		t.Fatalf("restart fail %+v", r)
	}

	if err := defaultRun(context.Background(), []string{"false"}); err == nil {
		t.Fatal("false succeeded")
	}
	_ = defaultRestart("linux")(context.Background(), "nginx.service")
	_ = defaultRestart("darwin")(context.Background(), "com.example.svc")

	if _, err := planTracked("brew", []string{"x"}); err == nil {
		t.Fatal("brew accepted")
	}
	if _, err := planTracked("pacman", []string{"bad;pkg"}); err == nil {
		t.Fatal("unsafe pkg")
	}
}

func TestApplyTrackedDenialBranches(t *testing.T) {
	env := newServeEnv(t)
	// tracked disabled
	policy := `{
  "schemaVersion": "1",
  "caller": {"uid": ` + itoa(env.uid) + `, "user": "tester"},
  "tracked": {"enabled": false},
  "system": {"enabled": false},
  "windows": [{"days": ["sun"], "start": "02:00", "end": "04:00", "timeZone": "UTC"}],
  "restart": {"mode": "none"}
}`
	path := env.layout.Path(env.layout.PolicyDir, env.layout.PolicyFile)
	if err := os.WriteFile(path, []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := env.start(t)
	defer func() { _ = srv.Close() }()
	r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"}})
	if r.OK || r.Result != ResultDenied || !strings.Contains(r.Reason, "tracked") {
		t.Fatalf("tracked disabled %+v", r)
	}
	_ = srv.Close()

	env2 := newServeEnv(t)
	srv2 := env2.start(t)
	defer func() { _ = srv2.Close() }()
	r = dialCall(t, srv2.SocketPath(), Request{V: 1, Op: OpApplyTracked, Manager: "dnf", Packages: []string{"nginx"}})
	if r.OK || !strings.Contains(r.Reason, "manager") {
		t.Fatalf("manager %+v", r)
	}
	r = dialCall(t, srv2.SocketPath(), Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx", "evil"}})
	if r.OK || !strings.Contains(r.Reason, "package") {
		t.Fatalf("partial packages %+v", r)
	}
	r = dialCall(t, srv2.SocketPath(), Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{}})
	if r.OK || r.Result != ResultDenied {
		t.Fatalf("empty packages %+v", r)
	}
}

func writeSystemPolicy(t *testing.T, env *serveEnv) {
	t.Helper()
	policy := `{
  "schemaVersion": "1",
  "caller": {"uid": ` + itoa(env.uid) + `, "user": "tester"},
  "tracked": {"enabled": true, "managers": ["apt", "pacman"], "packages": ["nginx"]},
  "system": {"enabled": true},
  "windows": [{"days": ["sun"], "start": "02:00", "end": "04:00", "timeZone": "UTC"}],
  "restart": {"mode": "services", "services": ["nginx.service"]}
}`
	path := env.layout.Path(env.layout.PolicyDir, env.layout.PolicyFile)
	if err := os.WriteFile(path, []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	env.host = helperpolicy.Host{
		OS:           "linux",
		MinCallerUID: 0,
		LookupUser:   func(string) (uint32, error) { return env.uid, nil },
		LookupUID:    func(uint32) (string, error) { return "tester", nil },
		LoadLocation: time.LoadLocation,
	}
}

func TestMain(m *testing.M) {
	refusalDelay = 0
	os.Exit(m.Run())
}

func TestCapName(t *testing.T) {
	if got := capName(strings.Repeat("a", 60000)); len(got) != 64 {
		t.Fatalf("%d bytes would reach the audit log", len(got))
	}
}
