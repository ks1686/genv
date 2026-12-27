//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/helperclient"
	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/helperserve"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

func TestApplyHelperDelegations_dialFailureLeavesElevationSkip(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "missing.sock")
	origPath, origCall := helperSocketPath, helperCall
	helperSocketPath = func() (string, error) { return sock, nil }
	helperCall = func(context.Context, string, helperserve.Request) (helperserve.Response, error) {
		t.Fatal("must not dial when socket is absent")
		return helperserve.Response{}, nil
	}
	t.Cleanup(func() { helperSocketPath, helperCall = origPath, origCall })

	skipped := []resolver.SkippedPackage{{
		ID: "curl", Manager: "apt", Reason: resolver.UnattendedElevationReason + ": sudo",
	}}
	actions := []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "curl", Manager: "apt", PkgName: "curl"}},
	}}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, helperRun{})
	if len(out.Upgraded) != 0 {
		t.Fatalf("upgraded=%v", out.Upgraded)
	}
	if len(out.Skipped) != 1 || out.Skipped[0].ID != "curl" {
		t.Fatalf("skipped=%v", out.Skipped)
	}
	if out.Skipped[0].Reason != skipped[0].Reason {
		t.Fatalf("reason mutated: %q", out.Skipped[0].Reason)
	}
}

func TestApplyHelperDelegations_applied(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origPath, origCall := helperSocketPath, helperCall
	helperSocketPath = func() (string, error) { return sock, nil }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if cfgDir, err := genvfile.DefaultDir(); err != nil || os.MkdirAll(cfgDir, 0o700) != nil {
		t.Fatal(err)
	}
	version := "1"
	origQuery := helperQueryVersion
	helperQueryVersion = func(string, string) (string, error) { return version, nil }
	t.Cleanup(func() { helperQueryVersion = origQuery })
	var saw helperserve.Request
	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "curl"), nil
		}
		saw = req
		version = "2"
		return helperserve.Response{V: 1, OK: true, Result: helperserve.ResultApplied, Op: helperserve.OpApplyTracked}, nil
	}
	t.Cleanup(func() { helperSocketPath, helperCall = origPath, origCall })

	lockPath := filepath.Join(dir, "genv.lock")
	lf := &genvfile.LockFile{
		SchemaVersion: "8",
		Packages:      []genvfile.LockedPackage{{ID: "curl", Manager: "apt", PkgName: "curl", InstalledVersion: "1"}},
	}
	if err := genvfile.WriteLock(lockPath, lf); err != nil {
		t.Fatal(err)
	}

	skipped := []resolver.SkippedPackage{{
		ID: "curl", Manager: "apt", Reason: resolver.UnattendedElevationReason,
	}}
	actions := []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "curl", Manager: "apt", PkgName: "curl", InstalledVersion: "1"}},
	}}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, lf, helperRun{lockPath: lockPath})
	if saw.Op != helperserve.OpApplyTracked || saw.Manager != "apt" || len(saw.Packages) != 1 || saw.Packages[0] != "curl" {
		t.Fatalf("request=%+v", saw)
	}
	if len(out.Upgraded) != 1 || out.Upgraded[0].ID != "curl" {
		t.Fatalf("upgraded=%v", out.Upgraded)
	}
	if len(out.Skipped) != 0 {
		t.Fatalf("skipped=%v", out.Skipped)
	}
	if lf.Packages[0].InstalledVersion != "2" || !out.LockChanged {
		t.Fatal("in-memory lock version was not updated")
	}
}

func TestApplyHelperDelegations_deferredAndDenied(t *testing.T) {
	origQuery := helperQueryVersion
	helperQueryVersion = func(string, string) (string, error) { return "1", nil }
	t.Cleanup(func() { helperQueryVersion = origQuery })
	dir := t.TempDir()
	sock := filepath.Join(dir, "sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origPath, origCall := helperSocketPath, helperCall
	helperSocketPath = func() (string, error) { return sock, nil }
	t.Cleanup(func() { helperSocketPath, helperCall = origPath, origCall })

	actions := []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "git", Manager: "apt", PkgName: "git"}},
	}}
	skipped := []resolver.SkippedPackage{{
		ID: "git", Manager: "apt", Reason: resolver.UnattendedElevationReason,
	}}

	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "git"), nil
		}
		return helperserve.Response{Result: helperserve.ResultDeferred, Reason: "outside maintenance window", OK: true}, nil
	}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, helperRun{})
	if len(out.Deferred) != 1 || !strings.Contains(out.Deferred[0].Reason, "outside") {
		t.Fatalf("deferred=%v", out.Deferred)
	}
	if len(out.Upgraded) != 0 {
		t.Fatalf("upgraded=%v", out.Upgraded)
	}

	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "git"), nil
		}
		return helperserve.Response{Result: helperserve.ResultDenied, Reason: "package not allowlisted"}, nil
	}
	out = applyHelperDelegations(context.Background(), nil, skipped, actions, nil, helperRun{})
	if len(out.Upgraded) != 0 {
		t.Fatalf("denied must not upgrade: %v", out.Upgraded)
	}
	if len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "denied") {
		t.Fatalf("skipped=%v", out.Skipped)
	}
}

func TestApplyHelperDelegations_ignoresNonHelperManagers(t *testing.T) {
	origCall := helperCall
	helperCall = func(context.Context, string, helperserve.Request) (helperserve.Response, error) {
		return helperserve.Response{}, errors.New("should not call")
	}
	t.Cleanup(func() { helperCall = origCall })

	skipped := []resolver.SkippedPackage{{
		ID: "docker", Manager: "winget", Reason: resolver.UnattendedElevationReason,
	}}
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, nil, helperRun{})
	if len(out.Skipped) != 1 || out.Skipped[0].Manager != "winget" {
		t.Fatalf("%v", out.Skipped)
	}
}

func TestApplyHelperDelegations_unreachableKeepsSkip(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origPath, origCall := helperSocketPath, helperCall
	helperSocketPath = func() (string, error) { return sock, nil }
	helperCall = func(context.Context, string, helperserve.Request) (helperserve.Response, error) {
		return helperserve.Response{}, errors.New("connection refused")
	}
	t.Cleanup(func() { helperSocketPath, helperCall = origPath, origCall })

	skipped := []resolver.SkippedPackage{{
		ID: "curl", Manager: "dnf", Reason: resolver.UnattendedElevationReason,
	}}
	actions := []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "curl", Manager: "dnf", PkgName: "curl"}},
	}}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, helperRun{})
	if len(out.Upgraded) != 0 || len(out.Skipped) != 1 {
		t.Fatalf("%+v", out)
	}
	if out.Skipped[0].Reason != skipped[0].Reason {
		t.Fatalf("want original elevation reason, got %q", out.Skipped[0].Reason)
	}
}

func helperStatus(manager string, pkgs ...string) helperserve.Response {
	b, _ := json.Marshal(helperpolicy.Summary{System: helperpolicy.SystemScope{Enabled: true}, Tracked: helperpolicy.TrackedSummary{Enabled: true, Managers: []string{manager}, Packages: pkgs}})
	return helperserve.Response{V: 1, OK: true, Result: helperserve.ResultApplied, Op: helperserve.OpStatus, Detail: b}
}

// fakeHelper installs a present socket, a fake helper and fake versions.
func fakeHelper(t *testing.T, versions map[string]string, call func(helperserve.Request) (helperserve.Response, error)) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := genvfile.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origPath, origCall, origQuery, origProbe := helperSocketPath, helperCall, helperQueryVersion, resolver.PrivilegeProbe
	t.Cleanup(func() {
		helperSocketPath, helperCall, helperQueryVersion, resolver.PrivilegeProbe = origPath, origCall, origQuery, origProbe
	})
	helperSocketPath = func() (string, error) { return sock, nil }
	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		return call(req)
	}
	helperQueryVersion = func(_, pkg string) (string, error) { return versions[pkg], nil }
	resolver.PrivilegeProbe = func() bool { return false }
}

func aptLock(ids ...string) (*genvfile.LockFile, []resolver.SkippedPackage) {
	lf := &genvfile.LockFile{SchemaVersion: "8"}
	var skipped []resolver.SkippedPackage
	for _, id := range ids {
		lf.Packages = append(lf.Packages, genvfile.LockedPackage{ID: id, Manager: "apt", PkgName: id, InstalledVersion: "1"})
		skipped = append(skipped, resolver.SkippedPackage{ID: id, Manager: "apt", Reason: resolver.UnattendedElevationReason})
	}
	return lf, skipped
}

func TestHelperDelegation_unlistedPackageDoesNotBlockTheRest(t *testing.T) {
	var sent []string
	versions := map[string]string{"nginx": "1", "git": "1"}
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		versions["nginx"] = "2"
		sent = req.Packages
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	lf, skipped := aptLock("git", "nginx")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{})
	if len(sent) != 1 || sent[0] != "nginx" {
		t.Fatalf("sent %v", sent)
	}
	if len(out.Upgraded) != 1 || out.Upgraded[0].ID != "nginx" || lf.Packages[1].InstalledVersion != "2" {
		t.Fatalf("upgraded %v lock %v", out.Upgraded, lf.Packages)
	}
	if len(out.Skipped) != 1 || out.Skipped[0].ID != "git" || !strings.Contains(out.Skipped[0].Reason, "root policy") {
		t.Fatalf("skipped %v", out.Skipped)
	}
}

func TestHelperDelegation_failureKeepsConfirmedUpgrades(t *testing.T) {
	versions := map[string]string{"nginx": "1", "git": "1"}
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx", "git"), nil
		}
		versions["nginx"] = "2"
		return helperserve.Response{Result: helperserve.ResultFailed, Reason: "restart: failed"}, nil
	})
	lf, skipped := aptLock("nginx", "git")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{})
	if len(out.Errors) != 1 || len(out.Upgraded) != 1 || out.Upgraded[0].ID != "nginx" {
		t.Fatalf("%+v", out)
	}
	if len(out.Skipped) != 1 || out.Skipped[0].ID != "git" {
		t.Fatalf("skipped %v", out.Skipped)
	}
	if lf.Packages[0].InstalledVersion != "2" || lf.Packages[1].InstalledVersion != "1" {
		t.Fatalf("lock %v", lf.Packages)
	}
}

// openRequests reads the journal of a lock file.
func openRequests(t *testing.T, lockPath string) []helperPending {
	t.Helper()
	p, err := readHelperPending(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHelperDelegation_unansweredRequestIsFollowedUp(t *testing.T) {
	versions := map[string]string{"nginx": "1"}
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		return helperserve.Response{}, helperclient.ErrNoResponse
	})
	lf, skipped := aptLock("nginx")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{lockPath: "/a.lock"})
	if len(out.Upgraded) != 0 || len(out.Skipped) != 1 || len(openRequests(t, "/a.lock")) != 1 {
		t.Fatalf("%+v pending %v", out, openRequests(t, "/a.lock"))
	}
	settleHelperRequests(nil, "/a.lock", out.settled, out.unanswered)
	if got, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil); len(got) != 0 || len(settled) != 0 {
		t.Fatalf("still running: %v %v", got, settled)
	}
	versions["nginx"] = "2"
	if got, settled := reconcileHelperRequests(context.Background(), nil, lf, "/other.lock", nil); len(got) != 0 || len(settled) != 0 {
		t.Fatalf("other spec: %v %v", got, settled)
	}
	// A crash before settling must not lose the upgrade or its restart, even
	// when the lock was already saved.
	for range 2 {
		pre := lockInstalledVersions(lf)
		got, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", pre)
		if len(got) != 1 || got[0].InstalledVersion != "2" || lf.Packages[0].InstalledVersion != "2" || pre["nginx"] != "1" {
			t.Fatalf("finished: %v pre %v", got, pre)
		}
		if len(settled) != 1 || len(openRequests(t, "/a.lock")) != 1 {
			t.Fatalf("dropped before it was settled: %v", settled)
		}
	}
	_, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil)
	settleHelperRequests(nil, "/a.lock", settled, nil)
	path, _ := helperPendingPath("/a.lock")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending file left behind: %v", err)
	}
}

// The first request is still running. The next run asks again and is refused,
// which must not drop the first one.
func TestHelperDelegation_refusedRetryKeepsTheFirstRequest(t *testing.T) {
	for _, result := range []string{helperserve.ResultDenied, helperserve.ResultDeferred} {
		versions := map[string]string{"nginx": "1", "git": "1"}
		answer := helperserve.Response{}
		err := helperclient.ErrNoResponse
		fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
			if req.Op == helperserve.OpStatus {
				return helperStatus("apt", "nginx", "git"), nil
			}
			return answer, err
		})
		lf, skipped := aptLock("nginx", "git")
		delegate := func(skipped []resolver.SkippedPackage) helperDelegateResult {
			out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{lockPath: "/a.lock"})
			settleHelperRequests(nil, "/a.lock", out.settled, out.unanswered)
			return out
		}
		delegate(skipped[:1])
		first := openRequests(t, "/a.lock")
		answer, err = helperserve.Response{Result: result, Reason: "update lock held"}, nil
		delegate(skipped)
		if p := openRequests(t, "/a.lock"); len(p) != 1 || p[0] != first[0] {
			t.Fatalf("%s: %v, want %v", result, p, first)
		}
		// The first request finished before a third one was answered.
		versions["nginx"] = "2"
		answer = helperserve.Response{OK: true, Result: helperserve.ResultApplied}
		out := delegate(skipped)
		if len(out.Upgraded) != 1 || out.From["nginx"] != "1" || len(openRequests(t, "/a.lock")) != 0 {
			t.Fatalf("%s: %+v", result, out)
		}
	}
}

func TestReconcileHelperRequests_oldEntries(t *testing.T) {
	versions := map[string]string{"nginx": "3"}
	fakeHelper(t, versions, nil)
	lf, _ := aptLock("nginx")
	reconcile := func(age time.Duration) (int, int) {
		p := helperPending{ID: "nginx", Manager: "apt", PkgName: "nginx", From: "1", SentAt: time.Now().Add(-age)}
		if err := writeHelperPending("/a.lock", []helperPending{p}); err != nil {
			t.Fatal(err)
		}
		up, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil)
		return len(up), len(settled)
	}
	// A two-day timer still finds an upgrade that finished late.
	if up, settled := reconcile(48 * time.Hour); up != 1 || settled != 1 {
		t.Fatalf("late upgrade: %d %d", up, settled)
	}
	versions["nginx"] = "1"
	if up, settled := reconcile(time.Hour); up != 0 || settled != 0 {
		t.Fatalf("may still be running: %d %d", up, settled)
	}
	if up, settled := reconcile(48 * time.Hour); up != 0 || settled != 1 {
		t.Fatalf("never happened: %d %d", up, settled)
	}
	versions["nginx"] = ""
	if up, settled := reconcile(48 * time.Hour); up != 0 || settled != 0 {
		t.Fatalf("version unreadable: %d %d", up, settled)
	}
	if _, settled := reconcile(2 * helperPendingAbandoned); settled != 1 {
		t.Fatal("abandoned entry kept")
	}
}

func TestHelperPending_damagedJournal(t *testing.T) {
	fakeHelper(t, map[string]string{"nginx": "1"}, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op != helperserve.OpStatus {
			t.Error("sent a request that could not be recorded")
		}
		return helperStatus("apt", "nginx"), nil
	})
	path, _ := helperPendingPath("/a.lock")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, skipped := aptLock("nginx")
	if out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{lockPath: "/a.lock"}); len(out.Errors) != 1 {
		t.Fatalf("%+v", out)
	}
	if _, err := os.Stat(path + ".damaged"); err != nil {
		t.Fatal(err)
	}
	if len(openRequests(t, "/a.lock")) != 0 {
		t.Fatal("the next run is still blocked")
	}
}

func TestHelperDelegation_requestIsRecordedBeforeItIsSent(t *testing.T) {
	versions := map[string]string{"nginx": "1", "git": "1", "curl": "1", "vim": ""}
	var recorded int
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx", "git", "curl", "vim"), nil
		}
		if len(req.Packages) != 3 { // vim has no readable version
			t.Errorf("sent %v", req.Packages)
		}
		recorded = len(openRequests(t, "/a.lock"))
		versions["nginx"], versions["curl"] = "2", "" // curl cannot be read
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	lf, skipped := aptLock("nginx", "git", "curl", "vim")
	lf.Packages[0].InstalledVersion = "" // an old lock without versions
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{lockPath: "/a.lock"})
	if recorded != 3 {
		t.Fatalf("recorded %d before sending", recorded)
	}
	// Only a changed version counts as an upgrade.
	if len(out.Upgraded) != 1 || out.Upgraded[0].ID != "nginx" || out.From["nginx"] != "1" || len(out.Skipped) != 3 {
		t.Fatalf("%+v", out)
	}
	settleHelperRequests(nil, "/a.lock", out.settled, out.unanswered)
	if p := openRequests(t, "/a.lock"); len(p) != 1 || p[0].ID != "curl" {
		t.Fatalf("pending %v", p)
	}
}

func TestHelperDelegation_sharedPackageName(t *testing.T) {
	versions := map[string]string{"nginx": "1"}
	var sent []string
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		sent, versions["nginx"] = req.Packages, "2"
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	lf, skipped := aptLock("nginx", "web")
	lf.Packages[1].PkgName = "nginx"
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{})
	if len(sent) != 1 || len(out.Upgraded) != 2 {
		t.Fatalf("sent %v upgraded %v", sent, out.Upgraded)
	}
}

// A pacman request upgrades the whole system, so it needs system.enabled and
// every tracked package in that database is checked afterwards.
func TestHelperDelegation_pacman(t *testing.T) {
	system := false
	versions := map[string]string{"nginx": "1", "yay-pkg": "1", "git": "1"}
	calls := 0
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			b, _ := json.Marshal(helperpolicy.Summary{System: helperpolicy.SystemScope{Enabled: system}, Tracked: helperpolicy.TrackedSummary{Enabled: true, Managers: []string{"pacman"}, Packages: []string{"nginx"}}})
			return helperserve.Response{OK: true, Result: helperserve.ResultApplied, Detail: b}, nil
		}
		if req.Op == helperserve.OpRefreshIndex {
			t.Error("pacman index refreshed as root")
		}
		calls++
		versions["nginx"], versions["yay-pkg"] = "2", "2"
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	origOutdated := helperPacmanOutdated
	t.Cleanup(func() { helperPacmanOutdated = origOutdated })
	helperPacmanOutdated = func(context.Context) (map[string]string, error) {
		return map[string]string{"glibc": "2", "nginx": "2"}, nil
	}
	lf := &genvfile.LockFile{SchemaVersion: "8", Packages: []genvfile.LockedPackage{
		{ID: "nginx", Manager: "pacman", PkgName: "nginx", InstalledVersion: "1"},
		{ID: "yay-pkg", Manager: "yay", PkgName: "yay-pkg", InstalledVersion: "1"},
		{ID: "git", Manager: "pacman", PkgName: "git", InstalledVersion: "1"},
	}}
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "nginx"}, {ID: "yay-pkg"}, {ID: "git"}}}

	if prep := refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{}); len(prep.extra) != 0 {
		t.Fatalf("system scope is off: %v", prep)
	}
	skip := []resolver.SkippedPackage{{ID: "nginx", Manager: "pacman", Reason: resolver.UnattendedElevationReason}}
	out := applyHelperDelegations(context.Background(), nil, skip, nil, lf, helperRun{})
	if calls != 0 || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "partial upgrades") {
		t.Fatalf("calls %d %+v", calls, out)
	}

	system = true
	prep := refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{})
	extra := prep.extra
	if len(extra) != 1 || extra[0].ID != "nginx" || !prep.pacmanChecked || prep.pacmanHold != "" {
		t.Fatalf("prep %+v", prep)
	}
	if got := addSkips(nil, extra, []string{"nginx"}); len(got) != 0 {
		t.Fatalf("deferred package sent anyway: %v", got)
	}
	if out := applyHelperDelegations(context.Background(), nil, extra, nil, lf, helperRun{}); calls != 0 || len(out.Deferred) != 1 {
		t.Fatalf("full upgrade without a check: calls %d %+v", calls, out)
	}
	// A full upgrade would also change packages the spec holds back.
	yay := "yay-pkg"
	pinned := &schema.GenvFile{Packages: []schema.Package{{ID: "nginx"}, {ID: yay, Version: "1"}, {ID: "git"}}}
	watched := &schema.GenvFile{Packages: spec.Packages, Services: map[string]schema.Service{"api": {
		Start: []string{"true"}, Watch: []string{yay}, RestartPolicy: "ifRunning", HealthCheck: &schema.HealthCheck{Command: []string{"true"}},
	}}}
	for name, c := range map[string]struct {
		spec    *schema.GenvFile
		filters output.UpgradeFilters
	}{
		"pinned":   {pinned, output.UpgradeFilters{}},
		"skipped":  {spec, output.UpgradeFilters{Skip: []string{yay}}},
		"only":     {spec, output.UpgradeFilters{Only: []string{"nginx", "git"}}},
		"skip mgr": {spec, output.UpgradeFilters{SkipManager: []string{"yay"}}},
		"only mgr": {spec, output.UpgradeFilters{OnlyManager: []string{"pacman"}}},
		"watching": {watched, output.UpgradeFilters{}},
	} {
		held := refreshIndexesViaHelper(context.Background(), nil, c.spec, lf, c.filters)
		if !strings.Contains(held.pacmanHold, yay) {
			t.Fatalf("%s: hold %q", name, held.pacmanHold)
		}
		if out := applyHelperDelegations(context.Background(), nil, extra, nil, lf, helperRun{prep: held}); calls != 0 || len(out.Deferred) != 1 {
			t.Fatalf("%s: calls %d %+v", name, calls, out)
		}
	}
	versions["git"] = ""
	if out := applyHelperDelegations(context.Background(), nil, extra, nil, lf, helperRun{prep: prep}); calls != 0 || len(out.Deferred) != 1 || !strings.Contains(out.Deferred[0].Reason, "git") {
		t.Fatalf("unknown version: calls %d %+v", calls, out)
	}
	versions["git"] = "1"
	out = applyHelperDelegations(context.Background(), nil, addSkips(nil, extra, nil), nil, lf, helperRun{prep: prep})
	if calls != 1 || len(out.Upgraded) != 2 || lf.Packages[1].InstalledVersion != "2" {
		t.Fatalf("calls %d %+v", calls, out)
	}
}

func TestHelperCallContext(t *testing.T) {
	for budget, want := range map[time.Duration]time.Duration{255 * time.Second: 195 * time.Second, 90 * time.Second: 60 * time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		call, stop := helperCallContext(ctx)
		d, _ := call.Deadline()
		if left := time.Until(d); left > want+time.Second || left < want-5*time.Second {
			t.Errorf("%s: left %s, want %s", budget, left, want)
		}
		stop()
		cancel()
	}
}

func TestRefreshIndexesViaHelper(t *testing.T) {
	var refreshed []string
	fakeHelper(t, nil, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		refreshed = append(refreshed, req.Op+" "+req.Manager)
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "nginx"}, {ID: "git"}, {ID: "vim"}}}
	lf, _ := aptLock("git", "nginx")
	lf.Packages = append(lf.Packages, genvfile.LockedPackage{ID: "vim", Manager: "dnf", PkgName: "vim"})
	refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{})
	if len(refreshed) != 1 || refreshed[0] != "refresh-index apt" { // vim is not allowlisted
		t.Fatalf("refreshed %v", refreshed)
	}

	refreshed = nil
	refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{Skip: []string{"nginx"}})
	resolver.PrivilegeProbe = func() bool { return true }
	refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{})
	if len(refreshed) != 0 {
		t.Fatalf("nothing to refresh, got %v", refreshed)
	}
}

func TestHelperDelegation_unsentRequestIsNotFollowedUp(t *testing.T) {
	fakeHelper(t, map[string]string{"nginx": "1"}, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		return helperserve.Response{}, helperclient.ErrNotSent
	})
	lf, skipped := aptLock("nginx")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{lockPath: "/a.lock"})
	settleHelperRequests(nil, "/a.lock", out.settled, out.unanswered)
	if p := openRequests(t, "/a.lock"); len(p) != 0 || len(out.Skipped) != 1 {
		t.Fatalf("%v %+v", p, out)
	}
}

func TestReconcileHelperRequests_v480Journal(t *testing.T) {
	versions := map[string]string{"nginx": "2", "git": "2"}
	fakeHelper(t, versions, nil)
	dir, err := genvfile.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "updates-helper-pending.json")
	// Old entries count too: the machine may have been off for weeks.
	entry := func(lock, id string) string {
		return `{"lock":"` + lock + `","id":"` + id + `","manager":"apt","pkgName":"` + id + `","sentAt":"` + time.Now().Add(-20*24*time.Hour).UTC().Format(time.RFC3339) + `"}`
	}
	old := "[" + entry("/a.lock", "nginx") + "," + entry("/a.lock", "git") + "," + entry("/b.lock", "nginx") + "]"
	if err := os.WriteFile(legacy, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, _ := aptLock("nginx", "git")
	lf.Packages[1].InstalledVersion = "" // no known earlier version: reported only
	if up, _ := reconcileHelperRequests(context.Background(), nil, lf, "/other.lock", nil); len(up) != 0 {
		t.Fatalf("other lock: %v", up)
	}
	// A crash after the lock is saved must not lose the restart.
	var settled []helperPending
	for range 2 {
		pre := lockInstalledVersions(lf)
		var up []genvfile.LockedPackage
		up, settled = reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", pre)
		if len(up) != 1 || pre["nginx"] != "1" || lf.Packages[0].InstalledVersion != "2" {
			t.Fatalf("%v %v", up, pre)
		}
	}
	settleHelperRequests(nil, "/a.lock", settled, nil)
	// Once settled, a later manual upgrade is not the helper's.
	versions["nginx"] = "3"
	if up, _ := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil); len(up) != 0 {
		t.Fatalf("repeated: %v", up)
	}
	// The old file stays for the other lock, and goes with its last entry.
	if left, err := os.ReadFile(legacy); err != nil || string(left) != old {
		t.Fatalf("old journal changed: %s %v", left, err)
	}
	if err := os.WriteFile(legacy, []byte("["+entry("/c.lock", "nginx")+"]"), 0o600); err != nil {
		t.Fatal(err)
	}
	reconcileHelperRequests(context.Background(), nil, lf, "/c.lock", nil)
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("old journal left behind: %v", err)
	}
}

func TestHelperDelegation_ambiguousID(t *testing.T) {
	fakeHelper(t, map[string]string{"nginx": "1", "vim": "1", "neovim": "1"}, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op != helperserve.OpStatus {
			t.Errorf("sent %v", req)
		}
		return helperStatus("apt", "vim", "neovim"), nil
	})
	lf, skipped := aptLock("editor")
	lf.Packages[0].PkgName = "vim"
	lf.Packages = append(lf.Packages, genvfile.LockedPackage{ID: "editor", Manager: "apt", PkgName: "neovim"})
	if out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, helperRun{}); len(out.Skipped) != 1 {
		t.Fatalf("%+v", out)
	}
	for i := range lf.Packages {
		lf.Packages[i].Manager = "pacman"
	}
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "editor"}}}
	if why := pacmanHold(spec, lf, output.UpgradeFilters{Skip: []string{"neovim"}}); !strings.Contains(why, "editor") {
		t.Fatalf("hold %q", why)
	}
}

func TestInstalledVersion_stopsWithContext(t *testing.T) {
	orig := helperQueryVersion
	t.Cleanup(func() { helperQueryVersion = orig })
	release := make(chan struct{})
	defer close(release)
	helperQueryVersion = func(string, string) (string, error) { <-release; return "1", nil }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if v := installedVersion(ctx, genvfile.LockedPackage{Manager: "apt", PkgName: "nginx"}); v != "" {
		t.Fatalf("got %q", v)
	}
}

func TestReconcileHelperRequests_ambiguousIDIsKept(t *testing.T) {
	fakeHelper(t, map[string]string{"nginx": "2"}, nil)
	lf, _ := aptLock("nginx")
	lf.Packages = append(lf.Packages, genvfile.LockedPackage{ID: "nginx", Manager: "apt", PkgName: "nginx-light"})
	p := helperPending{ID: "nginx", Manager: "apt", PkgName: "nginx", From: "1", SentAt: time.Now()}
	if err := writeHelperPending("/a.lock", []helperPending{p}); err != nil {
		t.Fatal(err)
	}
	if up, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil); len(up) != 0 || len(settled) != 0 {
		t.Fatalf("%v %v", up, settled)
	}
	lf.Packages = lf.Packages[:1]
	if up, _ := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil); len(up) != 1 {
		t.Fatalf("after the repair: %v", up)
	}
}

// A journal of genv v4.8.1 is a plain list. An unusable v4.8.0 journal must not
// keep its requests from being followed up.
func TestReconcileHelperRequests_v481Journal(t *testing.T) {
	fakeHelper(t, map[string]string{"nginx": "2"}, nil)
	dir, err := genvfile.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "updates-helper-pending.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, _ := helperPendingPath("/a.lock")
	list := `[{"id":"nginx","manager":"apt","pkgName":"nginx","from":"1","sentAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}]`
	if err := os.WriteFile(path, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, _ := aptLock("nginx")
	up, settled := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil)
	if len(up) != 1 || len(settled) != 1 {
		t.Fatalf("%v %v", up, settled)
	}
	// Repaired later, the old journal must not bring a settled request back.
	settleHelperRequests(nil, "/a.lock", settled, nil)
	old := `[{"lock":"/a.lock","id":"nginx","manager":"apt","pkgName":"nginx","sentAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}]`
	if err := os.WriteFile(filepath.Join(dir, "updates-helper-pending.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	lf.Packages[0].InstalledVersion = "1"
	if up, _ := reconcileHelperRequests(context.Background(), nil, lf, "/a.lock", nil); len(up) != 0 {
		t.Fatalf("settled request came back: %v", up)
	}
}

// Packages that hang must not keep a later one from being followed up.
func TestReconcileHelperRequests_slowQueries(t *testing.T) {
	fakeHelper(t, nil, nil)
	release := make(chan struct{})
	defer close(release)
	helperQueryVersion = func(_, name string) (string, error) {
		if name != "last" {
			<-release
		}
		return "2", nil
	}
	ids := []string{"a", "b", "c", "last"}
	lf, _ := aptLock(ids...)
	var pending []helperPending
	for _, id := range ids {
		pending = append(pending, helperPending{ID: id, Manager: "apt", PkgName: id, From: "1", SentAt: time.Now()})
	}
	if err := writeHelperPending("/a.lock", pending); err != nil {
		t.Fatal(err)
	}
	// genv v4.8.1 must be able to read it after a rollback.
	path, _ := helperPendingPath("/a.lock")
	var list []helperPending
	if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &list) != nil || len(list) != len(ids) {
		t.Fatalf("not a plain list: %s %v", data, err)
	}
	if err := writeHelperPending("/a.lock", pending); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if up, _ := reconcileHelperRequests(ctx, nil, lf, "/a.lock", nil); len(up) != 1 || up[0].ID != "last" {
		t.Fatalf("%v", up)
	}
}

func TestAppendLockEntry_sameEntryKeepsItsVersion(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "genv.lock.json")
	lp := genvfile.LockedPackage{ID: "nginx", Manager: "apt", PkgName: "nginx", InstalledVersion: "1"}
	if code := appendLockEntry(lockPath, lp, "linux"); code != exitOK {
		t.Fatal(code)
	}
	lp.InstalledVersion = ""
	if code := appendLockEntry(lockPath, lp, "linux"); code != exitOK {
		t.Fatal(code)
	}
	lf, err := genvfile.ReadLock(lockPath)
	if err != nil || len(lf.Packages) != 1 || lf.Packages[0].InstalledVersion != "1" {
		t.Fatalf("%+v %v", lf, err)
	}
}
