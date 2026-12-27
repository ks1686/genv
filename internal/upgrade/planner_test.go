package upgrade

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
	"github.com/ks1686/genv/internal/testutil"
)

// planAll skips outdated detection so planner unit tests exercise filter/constraint
// logic without requiring fake outdated CLIs.
var planAll = output.UpgradeFilters{All: true}

func withAvailableManagers(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		testutil.InstallFakeBinary(t, name, "exit 0")
	}
}

func TestBuildUpgradePlan_FiltersAll_skipsOutdatedDetection(t *testing.T) {
	// Given: brew outdated reports only git, but --all requests every package.
	testutil.InstallFakeBinary(t, "brew",
		`if [ "$1" = "outdated" ]; then echo '{"formulae":[{"name":"git","current_version":"2.44.0"}],"casks":[]}'; exit 0; fi`)

	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{
		Spec:    spec,
		Lock:    lock,
		Filters: output.UpgradeFilters{All: true},
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git", "jq"}) {
		t.Fatalf("Filters.All plan packages = %v, want [git jq]", gotIDs)
	}
}

func TestBuildUpgradePlan_RefreshThenOutdated_includes_package_absent_before_refresh(t *testing.T) {
	// Given: brew outdated is empty until brew update writes a marker.
	dir := t.TempDir()
	state := filepath.Join(dir, "refreshed")
	stateSh := strings.ReplaceAll(state, "\\", "/")
	testutil.InstallFakeBinary(t, "brew",
		`if [ "$1" = "update" ]; then touch '`+stateSh+`'; exit 0; fi
if [ "$1" = "outdated" ]; then
  if [ -f '`+stateSh+`' ]; then
    echo '{"formulae":[{"name":"jq","current_version":"1.7.1"}],"casks":[]}'
  else
    echo '{"formulae":[],"casks":[]}'
  fi
  exit 0
fi`)

	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	if len(plan.Refresh) != 1 || !slices.Equal(plan.Refresh[0].Cmd, []string{"brew", "update"}) {
		t.Fatalf("Refresh = %#v, want brew update", plan.Refresh)
	}
	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"jq"}) {
		t.Fatalf("outdated after refresh = %v, want [jq] (absent from pre-refresh outdated)", gotIDs)
	}
}

func TestBuildUpgradePlan_RefreshError_keepsAllWithWarning(t *testing.T) {
	testutil.InstallFakeBinary(t, "brew",
		`if [ "$1" = "update" ]; then echo boom >&2; exit 1; fi
if [ "$1" = "outdated" ]; then echo '{"formulae":[],"casks":[]}'; exit 0; fi`)

	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git", "jq"}) {
		t.Fatalf("keep-all after refresh error = %v, want [git jq]", gotIDs)
	}
	joined := strings.Join(plan.Warnings, "\n")
	if !strings.Contains(joined, "could not refresh brew") || !strings.Contains(joined, "keeping all") {
		t.Fatalf("warnings = %v, want refresh keep-all", plan.Warnings)
	}
}

func TestBuildUpgradePlan_FiltersAll_stillRefreshes(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "updated")
	markerSh := strings.ReplaceAll(marker, "\\", "/")
	testutil.InstallFakeBinary(t, "brew",
		`if [ "$1" = "update" ]; then touch '`+markerSh+`'; exit 0; fi
if [ "$1" = "outdated" ]; then echo '{"formulae":[{"name":"git","current_version":"2.44.0"}],"casks":[]}'; exit 0; fi`)

	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{
		Spec:    spec,
		Lock:    lock,
		Filters: output.UpgradeFilters{All: true},
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Filters.All must still run brew update: %v", err)
	}
	if len(plan.Refresh) != 1 || !slices.Equal(plan.Refresh[0].Cmd, []string{"brew", "update"}) {
		t.Fatalf("Refresh = %#v, want brew update on --all", plan.Refresh)
	}
	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git", "jq"}) {
		t.Fatalf("Filters.All packages = %v, want [git jq]", gotIDs)
	}
}

func TestBuildUpgradePlan_DetectOutdated_filters_to_outdated(t *testing.T) {
	// Given: two tracked brew packages, but a fake `brew outdated` reports only git.
	testutil.InstallFakeBinary(t, "brew",
		`if [ "$1" = "outdated" ]; then echo '{"formulae":[{"name":"git","current_version":"2.44.0"}],"casks":[]}'; exit 0; fi`)

	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	// When: the plan is built with default outdated detection (Filters.All false).
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	// Then: only the outdated package remains in the plan.
	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git"}) {
		t.Fatalf("outdated plan packages = %v, want [git]", gotIDs)
	}
}

func TestBuildUpgradePlan_Constraint_unconstrained_package_plans_normally(t *testing.T) {
	// Given: an unconstrained package tracked by a registered manager.
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}}}

	// When: the shared upgrade plan is built.
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: planAll})

	// Then: the package retains the existing upgrade behavior.
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	if len(plan.Actions) != 1 || !slices.Equal([]string{plan.Actions[0].LPs[0].ID}, []string{"git"}) {
		t.Fatalf("actions = %#v, want one action for git", plan.Actions)
	}
	if len(plan.Skipped) != 0 {
		t.Fatalf("skipped = %#v, want none", plan.Skipped)
	}
}

func TestBuildUpgradePlan_Constraint_constrained_packages_are_skipped_in_lock_order(t *testing.T) {
	// Given: two constrained packages separated by an unconstrained package in lock order.
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{
		{ID: "ripgrep", Version: "14.1.0"},
		{ID: "git"},
		{ID: "jq", Version: "1.7.x"},
	}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "ripgrep", Manager: "brew", PkgName: "ripgrep"},
	}}

	// When: the shared upgrade plan is built.
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: planAll})

	// Then: only the unconstrained package is planned and constraint skips retain lock order and identity.
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	if len(plan.Actions) != 1 || len(plan.Actions[0].LPs) != 1 || plan.Actions[0].LPs[0].ID != "git" {
		t.Fatalf("actions = %#v, want one action for git", plan.Actions)
	}
	wantSkipped := []struct {
		id      string
		manager string
	}{
		{id: "jq", manager: "brew"},
		{id: "ripgrep", manager: "brew"},
	}
	if len(plan.Skipped) != len(wantSkipped) {
		t.Fatalf("skipped = %#v, want %d constraint skips", plan.Skipped, len(wantSkipped))
	}
	for i, want := range wantSkipped {
		got := plan.Skipped[i]
		if got.ID != want.id || got.Manager != want.manager || got.Reason != "version-constrained package requires an explicit compatible target" {
			t.Errorf("skipped[%d] = %#v, want ID %q, manager %q, stable constraint reason", i, got, want.id, want.manager)
		}
	}
}

func TestBuildUpgradePlan_Constraint_mixed_batch_excludes_only_constrained_packages(t *testing.T) {
	// Given: a batch-capable manager tracks constrained and unconstrained packages together.
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{
		{ID: "git"},
		{ID: "jq", Version: "1.7.1"},
		{ID: "ripgrep"},
	}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "ripgrep", Manager: "brew", PkgName: "ripgrep"},
	}}

	// When: the shared upgrade plan is built.
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: planAll})

	// Then: the remaining unconstrained packages still form one batch.
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("actions = %#v, want one brew batch", plan.Actions)
	}
	gotIDs := make([]string, len(plan.Actions[0].LPs))
	for i, lp := range plan.Actions[0].LPs {
		gotIDs[i] = lp.ID
	}
	if !slices.Equal(gotIDs, []string{"git", "ripgrep"}) {
		t.Fatalf("batch IDs = %v, want [git ripgrep]", gotIDs)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].ID != "jq" {
		t.Fatalf("skipped = %#v, want only jq", plan.Skipped)
	}
}

func TestBuildUpgradePlan_Constraint_existing_package_filters_run_first(t *testing.T) {
	// Given: a constrained package selected by overlapping package filters.
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "jq", Version: "1.7.1"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "jq", Manager: "brew", PkgName: "jq"}}}
	tests := []struct {
		name       string
		filters    output.UpgradeFilters
		wantReason string
	}{
		{
			name:       "skip excludes before constraint evaluation",
			filters:    output.UpgradeFilters{All: true, Skip: []string{"jq"}},
			wantReason: "excluded by --skip",
		},
		{
			name:       "only takes precedence over skip before constraint evaluation",
			filters:    output.UpgradeFilters{All: true, Only: []string{"jq"}, Skip: []string{"jq"}},
			wantReason: "version-constrained package requires an explicit compatible target",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// When: the shared upgrade plan is built with the overlapping filters.
			plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: tt.filters})

			// Then: existing filter precedence determines which skip reason is reported.
			if err != nil {
				t.Fatalf("BuildUpgradePlan: %v", err)
			}
			if len(plan.Actions) != 0 {
				t.Fatalf("actions = %#v, want none", plan.Actions)
			}
			if len(plan.Skipped) != 1 || plan.Skipped[0].Reason != tt.wantReason {
				t.Fatalf("skipped = %#v, want reason %q", plan.Skipped, tt.wantReason)
			}
		})
	}
}

func TestBuildPlan(t *testing.T) {
	withAvailableManagers(t, "brew", "bun")
	spec := &schema.GenvFile{
		Packages: []schema.Package{
			{ID: "pkg1"},
			{ID: "pkg2"},
			{ID: "pkg3"},
		},
	}
	lock := &genvfile.LockFile{
		Packages: []genvfile.LockedPackage{
			{ID: "pkg1", Manager: "brew", PkgName: "pkg1"},
			{ID: "pkg2", Manager: "brew", PkgName: "pkg2"},
			{ID: "pkg3", Manager: "bun", PkgName: "pkg3"},
		},
	}

	tests := []struct {
		name        string
		filters     output.UpgradeFilters
		wantActions int
		wantSkipped int
		wantErr     bool
	}{
		{
			name:        "no filters",
			filters:     output.UpgradeFilters{All: true},
			wantActions: 2, // brew (batch), npm
			wantSkipped: 0,
		},
		{
			name: "only pkg1",
			filters: output.UpgradeFilters{
				All:  true,
				Only: []string{"pkg1"},
			},
			wantActions: 1,
			wantSkipped: 2,
		},
		{
			name: "skip pkg3",
			filters: output.UpgradeFilters{
				All:  true,
				Skip: []string{"pkg3"},
			},
			wantActions: 1, // brew batch
			wantSkipped: 1,
		},
		{
			name: "only manager brew",
			filters: output.UpgradeFilters{
				All:         true,
				OnlyManager: []string{"brew"},
			},
			wantActions: 1,
			wantSkipped: 1,
		},
		{
			name: "skip manager brew",
			filters: output.UpgradeFilters{
				All:         true,
				SkipManager: []string{"brew"},
			},
			wantActions: 1,
			wantSkipped: 2,
		},
		{
			name: "unknown manager",
			filters: output.UpgradeFilters{
				All:         true,
				OnlyManager: []string{"unknown"},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := Options{
				Spec:    spec,
				Lock:    lock,
				Filters: tt.filters,
			}
			plan, err := BuildPlan(opts)
			if (err != nil) != tt.wantErr {
				t.Errorf("BuildPlan() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				return
			}
			if len(plan.Actions) != tt.wantActions {
				t.Errorf("BuildPlan() actions = %v, want %v", len(plan.Actions), tt.wantActions)
			}
			if len(plan.Skipped) != tt.wantSkipped {
				t.Errorf("BuildPlan() skipped = %v, want %v", len(plan.Skipped), tt.wantSkipped)
			}
		})
	}
}

func TestBuildUpgradePlan_is_callable_without_cli_side_effects(t *testing.T) {
	// Given: a spec and lock that can be planned without file paths, hooks, or command IO.
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git", InstalledVersion: "1.0.0"}}}

	// When: the reusable planner is called directly, outside main.go flag parsing.
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: planAll})

	// Then: planning produces a reusable UpgradePlan and leaves execution results absent.
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}
	if len(plan.Actions) != 1 {
		t.Fatalf("plan actions = %d, want 1", len(plan.Actions))
	}
	result := UpgradeRunResult{Plan: plan}
	if len(result.Upgraded) != 0 || len(result.Errors) != 0 {
		t.Fatalf("empty run result = %#v, want no subprocess outcomes", result)
	}
	if lock.Packages[0].InstalledVersion != "1.0.0" {
		t.Fatalf("planner mutated lock version to %q", lock.Packages[0].InstalledVersion)
	}
}

func TestBuildUpgradePlan_SkipFilter_unmatched_is_config_drift(t *testing.T) {
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{
		Spec:    spec,
		Lock:    lock,
		Filters: output.UpgradeFilters{All: true, Skip: []string{"docker-desktop"}},
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git", "jq"}) {
		t.Fatalf("unmatched skip must not drop packages: got %v", gotIDs)
	}
	joined := strings.Join(plan.Warnings, "\n")
	if !strings.Contains(joined, "config-drift") {
		t.Fatalf("warnings = %v, want config-drift for unmatched skip", plan.Warnings)
	}
	if !strings.Contains(joined, "docker-desktop") || !strings.Contains(joined, "matched no tracked packages") {
		t.Fatalf("warnings = %v, want skip filter name and no-match reason", plan.Warnings)
	}
}

func TestBuildUpgradePlan_SkipFilter_match_skips_without_config_drift(t *testing.T) {
	withAvailableManagers(t, "brew")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
	}}

	plan, err := BuildUpgradePlan(UpgradeOptions{
		Spec:    spec,
		Lock:    lock,
		Filters: output.UpgradeFilters{All: true, Skip: []string{"jq"}},
	})
	if err != nil {
		t.Fatalf("BuildUpgradePlan: %v", err)
	}

	var gotIDs []string
	for _, a := range plan.Actions {
		for _, lp := range a.LPs {
			gotIDs = append(gotIDs, lp.ID)
		}
	}
	if !slices.Equal(gotIDs, []string{"git"}) {
		t.Fatalf("matched skip plan packages = %v, want [git]", gotIDs)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].ID != "jq" || plan.Skipped[0].Reason != "excluded by --skip" {
		t.Fatalf("skipped = %#v, want jq excluded by --skip", plan.Skipped)
	}
	for _, warn := range plan.Warnings {
		if strings.Contains(warn, "config-drift") || strings.Contains(warn, "matched no tracked packages") {
			t.Fatalf("matched skip should not warn about no-match, got %v", plan.Warnings)
		}
	}
}

func TestRunUpgrade_propagates_typed_action_failures(t *testing.T) {
	// Given: one synthetic failed upgrade action.
	mgr := upgradeFailureTestAdapter{}
	plan := UpgradePlan{Actions: []resolver.UpgradeAction{{
		LPs: []genvfile.LockedPackage{{ID: "alpha", Manager: "brew", PkgName: "alpha"}},
		Mgr: mgr,
		Cmd: []string{"false"},
	}}}

	// When: the shared upgrade executor runs it.
	result := RunUpgrade(context.Background(), UpgradeRunOptions{
		Plan:   plan,
		Lock:   &genvfile.LockFile{},
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
	})

	// Then: callers receive both the existing error slice and structured action identity.
	if len(result.Errors) != 1 {
		t.Fatalf("Errors = %v, want one", result.Errors)
	}
	if len(result.Failures) != 1 || !slices.Equal(result.Failures[0].IDs, []string{"alpha"}) {
		t.Fatalf("Failures = %#v, want alpha action failure", result.Failures)
	}
}

func TestBuildUpgradePlanIncludesOutdatedExternalRelease(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho tool-1.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	original := externalLatestVersion
	externalLatestVersion = func(context.Context, schema.Package) (string, error) { return "1.1.0", nil }
	t.Cleanup(func() { externalLatestVersion = original })
	pkg := schema.Package{ID: "tool", Prefer: "external", External: &schema.ExternalRecipe{Detect: schema.ExternalDetect{Command: []string{tool}, VersionRegex: `tool-([0-9.]+)`}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "tool", Manager: "external", PkgName: "tool", InstalledVersion: "1.0.0", External: &genvfile.ExternalReceipt{}}}}
	plan, err := BuildUpgradePlan(UpgradeOptions{Spec: &schema.GenvFile{Packages: []schema.Package{pkg}}, Lock: lock})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].External == nil || plan.Actions[0].External.ID != "tool" {
		t.Fatalf("plan = %+v", plan)
	}
}

type upgradeFailureTestAdapter struct{}

func (upgradeFailureTestAdapter) Name() string { return "test-failure" }
func (upgradeFailureTestAdapter) Available() bool {
	return true
}
func (upgradeFailureTestAdapter) NormalizeID(id string, managers map[string]string) (string, bool) {
	return id, false
}
func (upgradeFailureTestAdapter) PlanInstall(pkgName string) []string   { return nil }
func (upgradeFailureTestAdapter) PlanUninstall(pkgName string) []string { return nil }
func (upgradeFailureTestAdapter) PlanUpgrade(pkgName string) []string   { return nil }
func (upgradeFailureTestAdapter) PlanClean() [][]string                 { return nil }
func (upgradeFailureTestAdapter) Query(pkgName string) (bool, error)    { return true, nil }
func (upgradeFailureTestAdapter) ListInstalled() ([]string, error)      { return nil, nil }
func (upgradeFailureTestAdapter) QueryVersion(pkgName string) (string, error) {
	return "", nil
}

// `genv upgrade` upgrades all of Arch, so without checkupdates every tracked
// package may change.
func TestBuildUpgradePlan_archWithoutCheckupdates(t *testing.T) {
	testutil.InstallFakeBinary(t, "pacman", "exit 1")
	if _, err := exec.LookPath("checkupdates"); err == nil {
		t.Skip("checkupdates is installed")
	}
	opts := UpgradeOptions{
		Spec: &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}},
		Lock: &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "pacman", PkgName: "git"}}},
	}
	for _, full := range []bool{false, true} {
		opts.FullSystem = full
		plan, err := BuildUpgradePlan(opts)
		if err != nil {
			t.Fatal(err)
		}
		if (len(plan.Actions) == 1) != full || len(plan.Refresh) != 0 || !strings.Contains(strings.Join(plan.Warnings, " "), "pacman-contrib") {
			t.Fatalf("full=%v: %+v", full, plan)
		}
	}
}

// A full Arch upgrade for one package changes the others as well.
func TestRunUpgrade_archReportsOtherTrackedPackages(t *testing.T) {
	testutil.InstallFakeBinary(t, "pacman", `[ "$1" = "-Q" ] && printf "git 2\\nnginx 2\\njq 1\\n"; exit 0`)
	testutil.InstallFakeBinary(t, "sudo", "exit 0")
	lp := func(id string) genvfile.LockedPackage {
		return genvfile.LockedPackage{ID: id, Manager: "pacman", PkgName: id, InstalledVersion: "1"}
	}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{lp("git"), lp("nginx"), lp("jq")}}
	actions, _ := resolver.PlanUpgrade(lock.Packages[:1])
	got := RunUpgrade(context.Background(), UpgradeRunOptions{Plan: UpgradePlan{Actions: actions}, Lock: lock, Stdout: io.Discard, Stderr: io.Discard})
	if len(got.Errors) != 0 || len(got.Upgraded) != 2 || got.Upgraded[1].ID != "nginx" || lock.Packages[1].InstalledVersion != "2" || lock.Packages[2].InstalledVersion != "1" {
		t.Fatalf("%+v %+v", got, lock.Packages)
	}
}

func TestRecordSystemUpgrade(t *testing.T) {
	testutil.InstallFakeBinary(t, "pacman", `printf "nginx 2\\n"`)
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "nginx", Manager: "pacman", PkgName: "nginx", InstalledVersion: "1"}}}
	var result UpgradeRunResult
	for range 2 {
		lock.Packages[0].InstalledVersion = "1" // the second time, already in result
		RecordSystemUpgrade(lock, "", &result)
		if len(result.Upgraded) != 1 || result.Upgraded[0].InstalledVersion != "2" || lock.Packages[0].InstalledVersion != "2" {
			t.Fatalf("%+v %+v", result, lock.Packages)
		}
	}
}
