package upgrade

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	externalpkg "github.com/ks1686/genv/internal/external"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

func isolateFakeManagers(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		body := "#!/bin/sh\necho \"$0 $*\" >> '" + strings.ReplaceAll(logPath, "\\", "/") + "'\nexit 0\n"
		if runtime.GOOS == "windows" {
			path += ".cmd"
			body = "@echo off\r\necho %*>>\"" + logPath + "\"\r\n"
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return logPath
}

func assertNoManagerCalls(t *testing.T, logPath string) {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "" {
		t.Fatalf("package manager was executed:\n%s", b)
	}
}

func preflightRow(t *testing.T, rows []PreflightRow, id string) PreflightRow {
	t.Helper()
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		if row.Scope != ScopeTracked || row.Update != UpdateNotChecked {
			t.Fatalf("%s scope/update = %q/%q", id, row.Scope, row.Update)
		}
		return row
	}
	t.Fatalf("missing row %s in %+v", id, rows)
	return PreflightRow{}
}

func externalRecipe(id, version string, allow bool, install schema.ExternalInstall) schema.Package {
	return schema.Package{
		ID:      id,
		Version: version,
		External: &schema.ExternalRecipe{
			AllowBackgroundExecution: allow,
			Platforms: []schema.ExternalPlatform{{
				OS:      []string{"linux", "darwin", "windows"},
				Arch:    []string{"amd64", "arm64"},
				Install: install,
			}},
		},
	}
}

func TestBuildPreflight_classifiesTrackedPackagesWithoutCallingManagers(t *testing.T) {
	logPath := isolateFakeManagers(t, "brew", "apt-get")
	calls := 0
	origProbe := resolver.PrivilegeProbe
	resolver.PrivilegeProbe = func() bool {
		calls++
		return false
	}
	t.Cleanup(func() { resolver.PrivilegeProbe = origProbe })

	// An OS-absolute destination. "/usr/local/bin/sys" is not absolute on
	// Windows, and expandDestination rejects it.
	sysDest := filepath.Join(t.TempDir(), "sys")
	spec := &schema.GenvFile{Packages: []schema.Package{
		{ID: "git"},
		{ID: "curl"},
		{ID: "jq", Version: "1.7.1"},
		{ID: "ripgrep"},
		{ID: "bunpkg"},
		{ID: "untracked"},
		externalRecipe("installer", "", false, schema.ExternalInstall{Type: "script", Scope: "user"}),
		externalRecipe("direct", "", false, schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/direct"}),
		externalRecipe("sys", "", false, schema.ExternalInstall{Type: "direct", Scope: "system", Destination: sysDest}),
	}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "curl", Manager: "apt", PkgName: "curl"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "ripgrep", Manager: "brew", PkgName: "ripgrep"},
		{ID: "bunpkg", Manager: "bun", PkgName: "bunpkg"},
		{ID: "installer", Manager: "external", PkgName: "installer"},
		{ID: "direct", Manager: "external", PkgName: "direct"},
		{ID: "sys", Manager: "external", PkgName: "sys"},
	}}
	filters := output.UpgradeFilters{Skip: []string{"ripgrep"}, HooksSkipped: true}

	for i := range spec.Packages {
		if spec.Packages[i].External == nil {
			continue
		}
		if spec.Packages[i].ID == "direct" || spec.Packages[i].ID == "sys" || spec.Packages[i].ID == "installer" {
			spec.Packages[i].External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
		}
	}
	unknown := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Filters: filters, Privilege: PrivilegeUnknown})
	if calls != 0 {
		t.Fatalf("PrivilegeProbe calls = %d, want 0", calls)
	}
	assertNoManagerCalls(t, logPath)

	git := preflightRow(t, unknown.Rows, "git")
	if git.Verdict != VerdictEligible {
		t.Fatalf("git = %+v, want eligible", git)
	}
	curl := preflightRow(t, unknown.Rows, "curl")
	if curl.Verdict != VerdictUnknown || !strings.Contains(curl.Reason, "--probe-sudo") {
		t.Fatalf("curl = %+v, want unknown privilege", curl)
	}
	jq := preflightRow(t, unknown.Rows, "jq")
	if jq.Verdict != VerdictExcluded || jq.Reason != versionConstraintReason {
		t.Fatalf("jq = %+v, want version pin", jq)
	}
	ripgrep := preflightRow(t, unknown.Rows, "ripgrep")
	if ripgrep.Verdict != VerdictExcluded || ripgrep.Reason != "excluded by updates.skip" {
		t.Fatalf("ripgrep = %+v, want skip exclusion", ripgrep)
	}
	bunpkg := preflightRow(t, unknown.Rows, "bunpkg")
	if bunpkg.Verdict != VerdictDeferred || bunpkg.Reason != "manager not installed" {
		t.Fatalf("bunpkg = %+v, want missing manager", bunpkg)
	}
	installer := preflightRow(t, unknown.Rows, "installer")
	if installer.Verdict != VerdictDeferred || !strings.Contains(installer.Reason, "allowBackgroundExecution") {
		t.Fatalf("installer = %+v, want deferred script", installer)
	}
	direct := preflightRow(t, unknown.Rows, "direct")
	if direct.Verdict != VerdictEligible || !strings.Contains(direct.Reason, "checked at run time") {
		t.Fatalf("direct = %+v, want eligible user-scope external with runtime checks", direct)
	}
	sysNeeds, sysErr := externalpkg.SystemWriteNeedsElevation(sysDest)
	if sysErr != nil {
		t.Fatal(sysErr)
	}
	wantSys := VerdictEligible
	if sysNeeds {
		wantSys = VerdictDeferred
	}
	sys := preflightRow(t, unknown.Rows, "sys")
	if sys.Verdict != wantSys || strings.Contains(sys.Reason, "probe-sudo") {
		t.Fatalf("sys = %+v, want %s without a sudo probe", sys, wantSys)
	}
	if !slices.Contains(unknown.Warnings, `spec package "untracked" is not in the lock and is not tracked`) {
		t.Fatalf("warnings = %v, want untracked package", unknown.Warnings)
	}
	if strings.Contains(strings.Join(reasons(unknown.Rows), "\n"), "NOPASSWD") || strings.Contains(strings.Join(reasons(unknown.Rows), "\n"), "grant sudo") {
		t.Fatalf("reasons advise blanket sudo: %+v", unknown.Rows)
	}

	var refreshManagers []string
	for _, note := range unknown.Refresh {
		refreshManagers = append(refreshManagers, note.Manager+":"+string(note.Verdict))
	}
	if !slices.Equal(refreshManagers, []string{"brew:eligible", "apt:unknown"}) {
		t.Fatalf("refresh = %v", refreshManagers)
	}

	unavailable := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Filters: filters, Privilege: PrivilegeUnavailable})
	if preflightRow(t, unavailable.Rows, "curl").Verdict != VerdictDeferred {
		t.Fatalf("unavailable curl = %+v", preflightRow(t, unavailable.Rows, "curl"))
	}
	if preflightRow(t, unavailable.Rows, "git").Verdict != VerdictEligible {
		t.Fatal("user-owned brew package must stay eligible when privilege is unavailable")
	}
	if preflightRow(t, unavailable.Rows, "sys").Verdict != wantSys {
		t.Fatalf("unavailable system external = %+v, want %s", preflightRow(t, unavailable.Rows, "sys"), wantSys)
	}
	if unavailable.Refresh[1].Verdict != VerdictDeferred || !strings.Contains(unavailable.Refresh[1].Reason, "still considers") {
		t.Fatalf("apt refresh = %+v", unavailable.Refresh)
	}

	available := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Filters: filters, Privilege: PrivilegeAvailable})
	if preflightRow(t, available.Rows, "curl").Verdict != VerdictEligible {
		t.Fatalf("available curl = %+v", preflightRow(t, available.Rows, "curl"))
	}
	if got := preflightRow(t, available.Rows, "sys"); got.Verdict != wantSys || strings.Contains(got.Reason, "probe-sudo") {
		t.Fatalf("available system external = %+v, want %s; sudo access must not change it", got, wantSys)
	}
	assertNoManagerCalls(t, logPath)
	if calls != 0 {
		t.Fatalf("PrivilegeProbe calls after classify = %d, want 0", calls)
	}
}

func TestBuildPreflight_managerFiltersAndOnly(t *testing.T) {
	logPath := isolateFakeManagers(t, "brew", "bun")
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}, {ID: "jq"}, {ID: "pkg"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "pkg", Manager: "bun", PkgName: "pkg"},
	}}
	report := BuildPreflight(PreflightOptions{
		Spec:      spec,
		Lock:      lock,
		Privilege: PrivilegeAvailable,
		Filters:   output.UpgradeFilters{Only: []string{"git", "missing"}, SkipManager: []string{"bun"}},
	})
	assertNoManagerCalls(t, logPath)
	if preflightRow(t, report.Rows, "git").Verdict != VerdictEligible {
		t.Fatalf("git = %+v", preflightRow(t, report.Rows, "git"))
	}
	if preflightRow(t, report.Rows, "jq").Reason != "excluded by updates.only" {
		t.Fatalf("jq = %+v", preflightRow(t, report.Rows, "jq"))
	}
	// skip-manager is applied before package only when only-manager is empty.
	if preflightRow(t, report.Rows, "pkg").Reason != "excluded by updates.skipManagers" {
		t.Fatalf("pkg = %+v", preflightRow(t, report.Rows, "pkg"))
	}
	joined := strings.Join(report.Warnings, "\n")
	if !strings.Contains(joined, `updates.only "missing"`) {
		t.Fatalf("warnings = %v", report.Warnings)
	}
}

func TestBuildPreflight_onlyManagerExcludesBeforePackageOnly(t *testing.T) {
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}}}
	report := BuildPreflight(PreflightOptions{
		Spec:    spec,
		Lock:    lock,
		Filters: output.UpgradeFilters{Only: []string{"git"}, OnlyManager: []string{"apt"}},
	})
	row := preflightRow(t, report.Rows, "git")
	if row.Verdict != VerdictExcluded || row.Reason != "excluded by updates.onlyManagers" {
		t.Fatalf("git = %+v", row)
	}
}

func TestBuildPreflight_systemExternalIgnoresSudoPrivilege(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	dest := filepath.Join(dir, "nested", "tool")
	needs, err := externalpkg.SystemWriteNeedsElevation(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Skip("this process can write a mode 0555 directory")
	}
	sysPkg := externalRecipe("sys", "", false, schema.ExternalInstall{Type: "direct", Scope: "system", Destination: dest})
	sysPkg.External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
	spec := &schema.GenvFile{Packages: []schema.Package{sysPkg}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "sys", Manager: "external", PkgName: "sys"}}}
	report := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Privilege: PrivilegeAvailable})
	row := preflightRow(t, report.Rows, "sys")
	if row.Verdict != VerdictDeferred || strings.Contains(row.Reason, "probe-sudo") || !strings.Contains(row.Reason, "do not sudo") {
		t.Fatalf("writable privilege must not make a blocked system write eligible: %+v", row)
	}
}

func TestBuildPreflight_defersStaticUnattendedExternalRefusals(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "tool")
	rel, err := filepath.Rel(home, outside)
	if err != nil {
		t.Fatal(err)
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Skip("temp dir is inside the home directory")
	}
	unverified := externalRecipe("unverified", "", true, schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/unverified"})
	outsidePkg := externalRecipe("outside", "", false, schema.ExternalInstall{Type: "direct", Scope: "user", Destination: outside})
	outsidePkg.External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
	httpPkg := externalRecipe("httpurl", "", false, schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/httpurl"})
	httpPkg.External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
	httpPkg.External.Platforms[0].ArtifactURL = "http://example.com/tool"
	spec := &schema.GenvFile{Packages: []schema.Package{unverified, outsidePkg, httpPkg}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "unverified", Manager: "external", PkgName: "unverified"},
		{ID: "outside", Manager: "external", PkgName: "outside"},
		{ID: "httpurl", Manager: "external", PkgName: "httpurl"},
	}}
	report := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Privilege: PrivilegeAvailable})
	checks := []struct {
		id   string
		want string
	}{
		{id: "unverified", want: "interactive acknowledgement"},
		{id: "outside", want: "outside home"},
		{id: "httpurl", want: "insecure HTTP"},
	}
	for _, check := range checks {
		row := preflightRow(t, report.Rows, check.id)
		if row.Verdict != VerdictDeferred || !strings.Contains(row.Reason, check.want) {
			t.Fatalf("%s = %+v, want deferred %q", check.id, row, check.want)
		}
	}
}

func TestBuildPreflight_externalVersionConstraintStaysUnknown(t *testing.T) {
	direct := externalRecipe("direct", "1.2.3", false, schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/direct"})
	direct.External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
	spec := &schema.GenvFile{Packages: []schema.Package{direct}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "direct", Manager: "external", PkgName: "direct"}}}
	report := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Privilege: PrivilegeAvailable})
	row := preflightRow(t, report.Rows, "direct")
	if row.Verdict != VerdictUnknown || !strings.Contains(row.Reason, "version constraint") {
		t.Fatalf("pinned external = %+v", row)
	}
}

func TestBuildPreflight_missingLockAndFilterError(t *testing.T) {
	spec := &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}}
	missing := BuildPreflight(PreflightOptions{Spec: spec, Privilege: PrivilegeUnknown})
	if len(missing.Rows) != 0 || !slices.Contains(missing.Warnings, "no lock file: nothing tracked") {
		t.Fatalf("missing lock = %+v", missing)
	}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}}}
	bad := BuildPreflight(PreflightOptions{Spec: spec, Lock: lock, Filters: output.UpgradeFilters{OnlyManager: []string{"nope"}}})
	if len(bad.Errors) != 1 || !strings.Contains(bad.Errors[0], "unknown manager") {
		t.Fatalf("errors = %v", bad.Errors)
	}
	if len(bad.Rows) != 0 {
		t.Fatalf("rows = %+v, want none when filters are invalid", bad.Rows)
	}
}

func TestApplyFilters_matchesBuildUpgradePlan(t *testing.T) {
	withAvailableManagers(t, "brew", "bun")
	spec := &schema.GenvFile{Packages: []schema.Package{
		{ID: "pkg1"},
		{ID: "pkg2"},
		{ID: "pkg3"},
		{ID: "jq", Version: "1.7.1"},
	}}
	lock := &genvfile.LockFile{Packages: []genvfile.LockedPackage{
		{ID: "pkg1", Manager: "brew", PkgName: "pkg1"},
		{ID: "pkg2", Manager: "brew", PkgName: "pkg2"},
		{ID: "pkg3", Manager: "bun", PkgName: "pkg3"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "orphan", Manager: "brew", PkgName: "orphan"},
	}}
	filters := output.UpgradeFilters{All: true, Only: []string{"pkg1", "missing"}, Skip: []string{"nope"}}
	kept, skipped, warnings, err := ApplyFilters(spec, lock, filters)
	if err != nil {
		t.Fatal(err)
	}
	plan, planErr := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: filters})
	if planErr != nil {
		t.Fatal(planErr)
	}
	for _, warning := range warnings {
		if !slices.Contains(plan.Warnings, warning) {
			t.Fatalf("plan warnings %v missing %q", plan.Warnings, warning)
		}
	}
	for _, sk := range skipped {
		if !skipContains(plan.Skipped, sk) {
			t.Fatalf("plan skipped %+v missing %+v", plan.Skipped, sk)
		}
	}
	keptIDs := map[string]bool{}
	for _, lp := range kept {
		keptIDs[lp.ID] = true
	}
	for _, action := range plan.Actions {
		for _, lp := range action.LPs {
			if !keptIDs[lp.ID] {
				t.Fatalf("action package %s was not kept by ApplyFilters", lp.ID)
			}
		}
	}
	if !skipContains(plan.Skipped, resolver.SkippedPackage{ID: "jq", Manager: "brew", Reason: "excluded by --only"}) {
		t.Fatalf("jq skip = %+v", plan.Skipped)
	}

	pinnedFilters := output.UpgradeFilters{All: true}
	pinnedKept, _, _, err := ApplyFilters(spec, lock, pinnedFilters)
	if err != nil {
		t.Fatal(err)
	}
	pinnedPlan, err := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: pinnedFilters})
	if err != nil {
		t.Fatal(err)
	}
	foundPin := false
	for _, lp := range pinnedKept {
		if lp.ID == "jq" {
			foundPin = true
		}
	}
	if !foundPin {
		t.Fatal("pin stays in ApplyFilters kept set")
	}
	if !skipContains(pinnedPlan.Skipped, resolver.SkippedPackage{ID: "jq", Manager: "brew", Reason: versionConstraintReason}) {
		t.Fatalf("pinned plan skipped = %+v", pinnedPlan.Skipped)
	}

	_, _, _, filterErr := ApplyFilters(spec, lock, output.UpgradeFilters{OnlyManager: []string{"nope"}})
	_, planFilterErr := BuildUpgradePlan(UpgradeOptions{Spec: spec, Lock: lock, Filters: output.UpgradeFilters{All: true, OnlyManager: []string{"nope"}}})
	if filterErr == nil || planFilterErr == nil || filterErr.Error() != planFilterErr.Error() {
		t.Fatalf("filter err %v plan err %v", filterErr, planFilterErr)
	}
}

func skipContains(skipped []resolver.SkippedPackage, want resolver.SkippedPackage) bool {
	for _, sk := range skipped {
		if sk.ID == want.ID && sk.Manager == want.Manager && sk.Reason == want.Reason {
			return true
		}
	}
	return false
}

func reasons(rows []PreflightRow) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row.Reason + " " + row.NextStep
	}
	return out
}

func TestBuildPreflight_archIsLeftToTheHelper(t *testing.T) {
	isolateFakeManagers(t, "pacman")
	got := BuildPreflight(PreflightOptions{
		Spec:      &schema.GenvFile{Packages: []schema.Package{{ID: "git"}}},
		Lock:      &genvfile.LockFile{Packages: []genvfile.LockedPackage{{ID: "git", Manager: "pacman", PkgName: "git"}}},
		Privilege: PrivilegeAvailable,
	})
	if len(got.Rows) != 1 || got.Rows[0].Verdict != VerdictDeferred || !strings.Contains(got.Rows[0].Reason, "full system upgrade") {
		t.Fatalf("%+v", got)
	}
}
