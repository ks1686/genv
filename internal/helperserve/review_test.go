//go:build unix

package helperserve

import (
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
	for _, req := range []Request{{V: 99, Op: "flood"}, {V: 1, Op: "flood"}, {V: 1, Op: OpRefreshIndex, Manager: "pacman"}} {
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

	r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpRefreshIndex, Manager: "pacman"})
	if !r.OK || r.Result != ResultApplied {
		t.Fatalf("%+v", r)
	}
	env.mu.Lock()
	ran, restarts := slices.Clone(env.ran), env.restarts
	env.mu.Unlock()
	if len(ran) != 1 || !slices.Equal(ran[0], []string{"pacman", "-Sy", "--noconfirm"}) {
		t.Fatalf("ran %v", ran)
	}
	if restarts != 0 {
		t.Fatal("a refresh must not restart services")
	}
	for _, req := range []Request{
		{V: 1, Op: OpRefreshIndex, Manager: "apt"},
		{V: 1, Op: OpRefreshIndex, Manager: "pacman", Packages: []string{"nginx"}},
	} {
		if r := dialCall(t, srv.SocketPath(), req); r.OK || r.Result != ResultDenied {
			t.Fatalf("%+v -> %+v", req, r)
		}
	}
	env.setNow(time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	if r := dialCall(t, srv.SocketPath(), Request{V: 1, Op: OpRefreshIndex, Manager: "pacman"}); r.Result != ResultDeferred {
		t.Fatalf("outside window: %+v", r)
	}
}

func TestPlanRefresh(t *testing.T) {
	for _, m := range []string{"pacman", "apt", "dnf"} {
		if p, err := planRefresh(m); err != nil || len(p) < 2 {
			t.Fatalf("%s: %v %v", m, p, err)
		}
	}
	if _, err := planRefresh("brew"); err == nil {
		t.Fatal("brew accepted")
	}
	p, err := planTracked("pacman", []string{"nginx"})
	if err != nil || len(p) != 2 || p[0][1] != "-Sy" || p[1][1] != "-S" {
		t.Fatalf("pacman must refresh before it installs: %v %v", p, err)
	}
}

func TestAuditFailures(t *testing.T) {
	apply := Request{V: 1, Op: OpApplyTracked, Manager: "pacman", Packages: []string{"nginx"}}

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
