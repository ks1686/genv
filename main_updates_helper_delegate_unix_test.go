//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/helperserve"
	"github.com/ks1686/genv/internal/resolver"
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

	helperCall = func(context.Context, string, helperserve.Request) (helperserve.Response, error) {
		return helperserve.Response{Result: helperserve.ResultDeferred, Reason: "outside maintenance window", OK: true}, nil
	}
	out := applyHelperDelegations(context.Background(), nil, skipped, actions, nil, "")
	if len(out.Deferred) != 1 || !strings.Contains(out.Deferred[0].Reason, "outside") {
		t.Fatalf("deferred=%v", out.Deferred)
	}
	if len(out.Upgraded) != 0 {
		t.Fatalf("upgraded=%v", out.Upgraded)
	}

	helperCall = func(context.Context, string, helperserve.Request) (helperserve.Response, error) {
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
