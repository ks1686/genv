package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/upgrade"
)

func TestUpdatesRunOnce_marksPlanAndApplyUnattended(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	lockPath := filepath.Join(dir, "genv.lock.json")
	spec := `{"schemaVersion":"6","packages":[{"id":"alpha"}],"updates":{"enabled":true,"interval":"1h","autoApply":true}}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLock(t, lockPath, []genvfile.LockedPackage{{ID: "alpha", Manager: "brew", PkgName: "alpha", InstalledVersion: "1.0.0"}})

	origPlan := updatesBuildPlan
	origRun := updatesRunUpgrade
	t.Cleanup(func() {
		updatesBuildPlan = origPlan
		updatesRunUpgrade = origRun
	})
	var gotPlan upgrade.UpgradeOptions
	var gotRun upgrade.UpgradeRunOptions
	updatesBuildPlan = func(opts upgrade.UpgradeOptions) (upgrade.UpgradePlan, error) {
		gotPlan = opts
		return upgrade.UpgradePlan{}, nil
	}
	updatesRunUpgrade = func(_ context.Context, opts upgrade.UpgradeRunOptions) upgrade.UpgradeRunResult {
		gotRun = opts
		return upgrade.UpgradeRunResult{Plan: opts.Plan}
	}

	code := run([]string{"updates", "__run-once", "--file", specPath, "--lock-file", lockPath})
	if code != exitOK {
		t.Fatalf("code = %d, want %d", code, exitOK)
	}
	if !gotPlan.Unattended {
		t.Fatal("BuildUpgradePlan must run unattended for __run-once")
	}
	if !gotRun.Unattended {
		t.Fatal("RunUpgrade must run unattended for __run-once autoApply")
	}
}

// One package's failure must not cost another package its service restart: the
// lock already holds the new version, so no later run would find the change.
func TestUpdatesRunOnce_restartsAfterPartialFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	lockPath := filepath.Join(dir, "genv.lock.json")
	spec := `{"schemaVersion":"10","updates":{"enabled":true,"interval":"1h","autoApply":true},
	  "targets":{"ubuntu":{"packages":[{"id":"alpha"},{"id":"beta"}],
	    "services":{"api":{"start":["true"],"stop":["true"],"status":["true"],"watch":["alpha"],"restart_policy":"ifRunning"}}}}}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	alpha := genvfile.LockedPackage{ID: "alpha", Manager: "brew", PkgName: "alpha", InstalledVersion: "1"}
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{SchemaVersion: "10", Target: "ubuntu", GOOS: runtime.GOOS, Packages: []genvfile.LockedPackage{alpha}}); err != nil {
		t.Fatal(err)
	}
	origPlan, origRun := updatesBuildPlan, updatesRunUpgrade
	t.Cleanup(func() { updatesBuildPlan, updatesRunUpgrade = origPlan, origRun })
	updatesBuildPlan = func(upgrade.UpgradeOptions) (upgrade.UpgradePlan, error) { return upgrade.UpgradePlan{}, nil }
	updatesRunUpgrade = func(_ context.Context, opts upgrade.UpgradeRunOptions) upgrade.UpgradeRunResult {
		opts.Lock.Packages[0].InstalledVersion = "2"
		if err := genvfile.WriteLock(opts.LockPath, opts.Lock); err != nil {
			t.Error(err)
		}
		return upgrade.UpgradeRunResult{Plan: opts.Plan, Upgraded: []genvfile.LockedPackage{opts.Lock.Packages[0]}, Errors: []error{errors.New("beta failed")}}
	}
	if code := run([]string{"updates", "__run-once", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"}); code != exitLogic {
		t.Fatalf("code = %d, want %d", code, exitLogic)
	}
	path, err := updatesLogPath()
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(log), "service=api") {
		t.Fatalf("api was not considered for a restart (%v):\n%s", err, log)
	}
}
