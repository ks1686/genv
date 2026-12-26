//go:build unix

package helperserve

import (
	"context"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func auditText(t *testing.T, env *serveEnv) string {
	t.Helper()
	raw, err := os.ReadFile(env.layout.Abs(env.layout.AuditLog))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
}

func TestIdleStrangers(t *testing.T) {
	env := newServeEnv(t)
	srv := env.start(t)
	defer func() { _ = srv.Close() }()

	env.setPeer(env.uid + 1)
	var idle []net.Conn
	defer func() {
		for _, c := range idle {
			_ = c.Close()
		}
	}()
	for range maxConcurrentConns + maxUntrustedConns + 4 {
		c, err := net.DialTimeout("unix", srv.SocketPath(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	// The server closes the surplus once the strangers' own slots are full.
	// Seeing that proves every earlier connection was already sorted.
	last := idle[len(idle)-1]
	_ = last.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := last.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatalf("surplus stranger was not closed: %v", err)
	}
	env.setPeer(env.uid)
	if r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpPing}); r.Result != ResultPong {
		t.Fatalf("caller blocked: %+v", r)
	}
}

func TestStrangersNotAudited(t *testing.T) {
	env := newServeEnv(t)
	srv := env.start(t)
	defer func() { _ = srv.Close() }()
	env.setPeer(env.uid + 1)
	for _, req := range []Request{{V: 99, Op: "flood"}, {V: 1, Op: "flood"}, {V: 1, Op: OpRefreshIndex, Manager: "apt"}} {
		if r := dialCall(t, srv.SocketPath(), req); r.OK || !strings.Contains(r.Reason, "uid") {
			t.Fatalf("%+v", r)
		}
	}
	if got := auditText(t, env); got != "" {
		t.Fatalf("audit log written: %s", got)
	}
}

func TestRefreshIndex(t *testing.T) {
	env := newServeEnv(t)
	writeSystemPolicy(t, env) // restarts nginx.service after an upgrade
	srv := env.start(t)
	defer func() { _ = srv.Close() }()

	r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpRefreshIndex, Manager: "apt"})
	if !r.OK || r.Result != ResultApplied {
		t.Fatalf("%+v", r)
	}
	env.mu.Lock()
	ran, restarts := slices.Clone(env.ran), env.restarts
	env.mu.Unlock()
	if len(ran) != 1 || !slices.Equal(ran[0], []string{"apt-get", "update"}) {
		t.Fatalf("ran %v", ran)
	}
	if restarts != 0 {
		t.Fatal("a refresh must not restart services")
	}
	for _, req := range []Request{
		{V: 1, Op: OpRefreshIndex, Manager: "dnf"},
		{V: 1, Op: OpRefreshIndex, Manager: "pacman"}, // would set up a partial upgrade
		{V: 1, Op: OpRefreshIndex, Manager: "apt", Packages: []string{"nginx"}},
	} {
		if r := dialCall(t, srv.SocketPath(), req); r.OK || r.Result != ResultDenied {
			t.Fatalf("%+v -> %+v", req, r)
		}
	}
	env.setNow(time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	if r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpRefreshIndex, Manager: "apt"}); r.Result != ResultDeferred {
		t.Fatalf("outside window: %+v", r)
	}
}

func TestPlanRefresh(t *testing.T) {
	if p, err := planRefresh("apt"); err != nil || len(p) != 2 {
		t.Fatalf("apt: %v %v", p, err)
	}
	for _, m := range []string{"pacman", "dnf", "brew"} {
		if _, err := planRefresh(m); err == nil {
			t.Fatalf("%s accepted", m)
		}
	}
	p, err := planTracked("pacman", []string{"nginx"})
	if err != nil || len(p) != 1 || !slices.Equal(p[0], []string{"pacman", "-Syu", "--noconfirm"}) {
		t.Fatalf("pacman must only do full upgrades: %v %v", p, err)
	}
}

func TestAuditFailures(t *testing.T) {
	apply := Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"}}

	// Nothing runs when the start cannot be recorded.
	t.Run("start", func(t *testing.T) {
		env := newServeEnv(t)
		srv := env.start(t)
		defer func() { _ = srv.Close() }()
		if err := os.Mkdir(env.layout.Abs(env.layout.AuditLog), 0o755); err != nil {
			t.Fatal(err)
		}
		r := dialCall(t, srv.SocketPath(), apply)
		if r.OK || r.Result != ResultFailed || !strings.Contains(r.Reason, "audit") {
			t.Fatalf("%+v", r)
		}
		env.mu.Lock()
		defer env.mu.Unlock()
		if len(env.ran) != 0 {
			t.Fatalf("ran %v", env.ran)
		}
	})

	// An upgrade that finished stays applied.
	t.Run("end", func(t *testing.T) {
		env := newServeEnv(t)
		log := env.layout.Abs(env.layout.AuditLog)
		env.runHook = func([]string) {
			_ = os.Remove(log)
			_ = os.Mkdir(log, 0o755)
		}
		srv := env.start(t)
		defer func() { _ = srv.Close() }()
		r := dialCall(t, srv.SocketPath(), apply)
		if !r.OK || r.Result != ResultApplied || !strings.Contains(r.Reason, "audit") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestPacmanNeedsSystemScope(t *testing.T) {
	apply := Request{V: 1, Op: OpApplyPacman, Manager: "pacman", Packages: []string{"nginx"}}
	for _, system := range []bool{false, true} {
		env := newServeEnv(t)
		writeSystemPolicy(t, env)
		path := env.layout.Path(env.layout.PolicyDir, env.layout.PolicyFile)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !system {
			raw = []byte(strings.Replace(string(raw), `"system": {"enabled": true}`, `"system": {"enabled": false}`, 1))
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		srv := env.start(t)
		// Each operation refuses the other's manager, so a genv and a helper of
		// different versions never do a partial upgrade together.
		for _, req := range []Request{
			{V: 1, Op: OpApplyTracked, Manager: "pacman", Packages: []string{"nginx"}},
			{V: 1, Op: OpApplyPacman, Manager: "apt", Packages: []string{"nginx"}},
		} {
			if r := dialCall(t, srv.SocketPath(), req); r.Result != ResultDenied {
				t.Fatalf("%+v: %+v", req, r)
			}
		}
		r := dialCall(t, srv.SocketPath(), apply)
		_ = srv.Close()
		if system != (r.Result == ResultApplied) || !system && !strings.Contains(r.Reason, "partial") {
			t.Fatalf("system=%v: %+v", system, r)
		}
		if ran := len(env.ran); system != (ran == 1) {
			t.Fatalf("system=%v ran %v", system, env.ran)
		}
	}
}

func TestDuplicatePackageNames(t *testing.T) {
	env := newServeEnv(t)
	srv := env.start(t)
	defer func() { _ = srv.Close() }()
	r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx", "nginx"}})
	if r.Result != ResultApplied {
		t.Fatalf("%+v", r)
	}
}

// A stop waits for the running package command and its restarts, answers the
// client, and is not held up by a connection that never sent a request.
func TestStopWaitsForRunningUpgrade(t *testing.T) {
	env := newServeEnv(t)
	writeSystemPolicy(t, env)
	running, release := make(chan struct{}), make(chan struct{})
	env.runHook = func(argv []string) {
		if len(argv) > 1 && argv[1] == "install" {
			close(running)
			<-release
		}
	}
	srv, ctx, stop, done := env.startCancelable(t)
	defer func() { _ = srv.Close() }()
	idle, err := net.Dial("unix", srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.Close() }()
	answer := make(chan Response, 1)
	sock := srv.SocketPath()
	go func() {
		answer <- dialCall(t, sock, Request{V: 1, Op: OpApplyTracked, Manager: "apt", Packages: []string{"nginx"}})
	}()
	<-running
	stop()
	<-ctx.Done()
	select {
	case <-done:
		t.Fatal("stopped during a package transaction")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if r := <-answer; r.Result != ResultApplied {
		t.Fatalf("%+v", r)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop after the upgrade finished")
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if env.restarts != 1 {
		t.Fatalf("restarts %d", env.restarts)
	}
}

func TestRunSurvivesStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := defaultRun(ctx, []string{"sleep", "0.4"}); err != nil {
		t.Fatalf("a stop killed the command: %v", err)
	}
	if err := defaultRun(ctx, []string{"true"}); err == nil {
		t.Fatal("started a new command while stopping")
	}
}
