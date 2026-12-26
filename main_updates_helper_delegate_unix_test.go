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
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, "")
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
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, lf, lockPath)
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
	dir := t.TempDir()
	sock := filepath.Join(dir, "sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origPath, origCall := helperSocketPath, helperCall
	helperSocketPath = func() (string, error) { return sock, nil }
	t.Cleanup(func() { helperSocketPath, helperCall = origPath, origCall })

	actions := []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "git", Manager: "pacman", PkgName: "git"}},
	}}
	skipped := []resolver.SkippedPackage{{
		ID: "git", Manager: "pacman", Reason: resolver.UnattendedElevationReason,
	}}

	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("pacman", "git"), nil
		}
		return helperserve.Response{Result: helperserve.ResultDeferred, Reason: "outside maintenance window", OK: true}, nil
	}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, "")
	if len(out.Deferred) != 1 || !strings.Contains(out.Deferred[0].Reason, "outside") {
		t.Fatalf("deferred=%v", out.Deferred)
	}
	if len(out.Upgraded) != 0 {
		t.Fatalf("upgraded=%v", out.Upgraded)
	}

	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("pacman", "git"), nil
		}
		return helperserve.Response{Result: helperserve.ResultDenied, Reason: "package not allowlisted"}, nil
	}
	out = applyHelperDelegations(context.Background(), nil, skipped, actions, nil, "")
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
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, nil, "")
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
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, "")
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
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, "")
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
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, "")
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

func TestHelperDelegation_unansweredRequestIsFollowedUp(t *testing.T) {
	versions := map[string]string{"nginx": "1"}
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
		return helperserve.Response{}, helperclient.ErrNoResponse
	})
	lf, skipped := aptLock("nginx")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, "/a.lock")
	if len(out.Upgraded) != 0 || len(out.Skipped) != 1 || len(readHelperPending()) != 1 {
		t.Fatalf("%+v pending %v", out, readHelperPending())
	}
	if got, settled := reconcileHelperRequests(nil, lf, "/a.lock", nil); len(got) != 0 || len(settled) != 0 {
		t.Fatalf("still running: %v %v", got, settled)
	}
	versions["nginx"] = "2"
	if got, settled := reconcileHelperRequests(nil, lf, "/other.lock", nil); len(got) != 0 || len(settled) != 0 {
		t.Fatalf("other spec: %v %v", got, settled)
	}
	// A crash before settling must not lose the upgrade or its restart, even
	// when the lock was already saved.
	for range 2 {
		pre := lockInstalledVersions(lf)
		got, settled := reconcileHelperRequests(nil, lf, "/a.lock", pre)
		if len(got) != 1 || got[0].InstalledVersion != "2" || lf.Packages[0].InstalledVersion != "2" || pre["nginx"] != "1" {
			t.Fatalf("finished: %v pre %v", got, pre)
		}
		if len(settled) != 1 || len(readHelperPending()) != 1 {
			t.Fatalf("dropped before it was settled: %v", settled)
		}
	}
	_, settled := reconcileHelperRequests(nil, lf, "/a.lock", nil)
	settleHelperRequests(nil, settled, nil)
	path, _ := helperPendingPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending file left behind: %v", err)
	}
}

func TestReconcileHelperRequests_oldEntries(t *testing.T) {
	versions := map[string]string{"nginx": "3"}
	fakeHelper(t, versions, nil)
	lf, _ := aptLock("nginx")
	entry := func(age time.Duration, lock string) helperPending {
		return helperPending{Lock: lock, ID: "nginx", Manager: "apt", PkgName: "nginx", From: "1", SentAt: time.Now().Add(-age)}
	}
	reconcile := func(p helperPending) (int, int) {
		if err := writeHelperPending([]helperPending{p}); err != nil {
			t.Fatal(err)
		}
		up, settled := reconcileHelperRequests(nil, lf, "/a.lock", nil)
		return len(up), len(settled)
	}
	// A two-day timer still finds an upgrade that finished late.
	if up, settled := reconcile(entry(48*time.Hour, "/a.lock")); up != 1 || settled != 1 {
		t.Fatalf("late upgrade: %d %d", up, settled)
	}
	versions["nginx"] = "1"
	if up, settled := reconcile(entry(time.Hour, "/a.lock")); up != 0 || settled != 0 {
		t.Fatalf("may still be running: %d %d", up, settled)
	}
	if up, settled := reconcile(entry(48*time.Hour, "/a.lock")); up != 0 || settled != 1 {
		t.Fatalf("never happened: %d %d", up, settled)
	}
	versions["nginx"] = ""
	if up, settled := reconcile(entry(48*time.Hour, "/a.lock")); up != 0 || settled != 0 {
		t.Fatalf("version unreadable: %d %d", up, settled)
	}
	if _, settled := reconcile(entry(2*helperPendingAbandoned, "/gone.lock")); settled != 1 {
		t.Fatal("abandoned entry kept")
	}
}

func TestHelperDelegation_requestIsRecordedBeforeItIsSent(t *testing.T) {
	versions := map[string]string{"nginx": "1", "git": "1", "curl": "1"}
	var recorded int
	fakeHelper(t, versions, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx", "git", "curl"), nil
		}
		recorded = len(readHelperPending())
		versions["nginx"], versions["curl"] = "2", "" // curl cannot be read
		return helperserve.Response{OK: true, Result: helperserve.ResultApplied}, nil
	})
	lf, skipped := aptLock("nginx", "git", "curl")
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, "/a.lock")
	if recorded != 3 {
		t.Fatalf("recorded %d before sending", recorded)
	}
	// Only a changed version counts as an upgrade.
	if len(out.Upgraded) != 1 || out.Upgraded[0].ID != "nginx" || len(out.Skipped) != 2 {
		t.Fatalf("%+v", out)
	}
	settleHelperRequests(nil, out.settled, out.unanswered)
	if p := readHelperPending(); len(p) != 1 || p[0].ID != "curl" {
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
	out := applyHelperDelegations(context.Background(), nil, skipped, nil, lf, "")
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
	origOut := helperUserOutput
	t.Cleanup(func() { helperUserOutput = origOut })
	helperUserOutput = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name != "checkupdates" {
			t.Errorf("ran %s", name)
		}
		return []byte("glibc 1 -> 2\nnginx 1 -> 2\n"), nil
	}
	lf := &genvfile.LockFile{SchemaVersion: "8", Packages: []genvfile.LockedPackage{
		{ID: "nginx", Manager: "pacman", PkgName: "nginx", InstalledVersion: "1"},
		{ID: "yay-pkg", Manager: "yay", PkgName: "yay-pkg", InstalledVersion: "1"},
		{ID: "git", Manager: "pacman", PkgName: "git", InstalledVersion: "1"},
	}}
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "nginx"}, {ID: "yay-pkg"}, {ID: "git"}}}

	if extra := refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{}); len(extra) != 0 {
		t.Fatalf("system scope is off: %v", extra)
	}
	skip := []resolver.SkippedPackage{{ID: "nginx", Manager: "pacman", Reason: resolver.UnattendedElevationReason}}
	out := applyHelperDelegations(context.Background(), nil, skip, nil, lf, "")
	if calls != 0 || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "partial upgrades") {
		t.Fatalf("calls %d %+v", calls, out)
	}

	system = true
	extra := refreshIndexesViaHelper(context.Background(), nil, spec, lf, output.UpgradeFilters{})
	if len(extra) != 1 || extra[0].ID != "nginx" {
		t.Fatalf("extra %v", extra)
	}
	if got := addSkips(nil, extra, []string{"nginx"}); len(got) != 0 {
		t.Fatalf("deferred package sent anyway: %v", got)
	}
	out = applyHelperDelegations(context.Background(), nil, addSkips(nil, extra, nil), nil, lf, "")
	if calls != 1 || len(out.Upgraded) != 2 || lf.Packages[1].InstalledVersion != "2" {
		t.Fatalf("calls %d %+v", calls, out)
	}
}

func TestHelperCallContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 255*time.Second)
	defer cancel()
	call, stop := helperCallContext(ctx)
	defer stop()
	d, _ := call.Deadline()
	if left := time.Until(d); left > 196*time.Second || left < 190*time.Second {
		t.Fatalf("left %s", left)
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
