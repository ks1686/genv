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
	var saw helperserve.Request
	helperCall = func(_ context.Context, _ string, req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "curl"), nil
		}
		saw = req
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
	if lf.Packages[0].InstalledVersion == "" {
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
	b, _ := json.Marshal(helperpolicy.Summary{Tracked: helperpolicy.TrackedSummary{Enabled: true, Managers: []string{manager}, Packages: pkgs}})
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
	fakeHelper(t, map[string]string{"nginx": "2", "git": "1"}, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx"), nil
		}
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
	fakeHelper(t, map[string]string{"nginx": "2", "git": "1"}, func(req helperserve.Request) (helperserve.Response, error) {
		if req.Op == helperserve.OpStatus {
			return helperStatus("apt", "nginx", "git"), nil
		}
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
	if got := reconcileHelperRequests(nil, lf, "/a.lock"); len(got) != 0 || len(readHelperPending()) != 1 {
		t.Fatalf("still running: %v", got)
	}
	versions["nginx"] = "2"
	if got := reconcileHelperRequests(nil, lf, "/other.lock"); len(got) != 0 || len(readHelperPending()) != 1 {
		t.Fatalf("other spec: %v", got)
	}
	got := reconcileHelperRequests(nil, lf, "/a.lock")
	if len(got) != 1 || got[0].InstalledVersion != "2" || lf.Packages[0].InstalledVersion != "2" {
		t.Fatalf("finished: %v", got)
	}
	path, _ := helperPendingPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending file left behind: %v", err)
	}
	old := helperPending{Lock: "/a.lock", ID: "nginx", Manager: "apt", PkgName: "nginx", SentAt: time.Now().Add(-2 * helperPendingMaxAge)}
	if err := writeHelperPending([]helperPending{old}); err != nil {
		t.Fatal(err)
	}
	versions["nginx"] = "3"
	if got := reconcileHelperRequests(nil, lf, "/a.lock"); len(got) != 0 || len(readHelperPending()) != 0 {
		t.Fatalf("expired: %v", got)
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
	if len(refreshed) != 1 || refreshed[0] != "refresh-index apt" {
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
