package upgrade

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/ks1686/genv/internal/adapter"
	externalpkg "github.com/ks1686/genv/internal/external"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
	"github.com/ks1686/genv/internal/version"
)

type UpgradeOptions struct {
	Spec *schema.GenvFile
	Lock *genvfile.LockFile
	// Filters control which packages are planned. When Filters.All is false
	// (the default), the plan is narrowed to packages with an update available
	// via each manager's OutdatedLister. Filters.All true restores brute-force
	// planning of every unconstrained tracked package (`genv upgrade --all`).
	Filters output.UpgradeFilters
	// Context bounds index refresh (and is reserved for later planner work).
	// Nil means context.Background. The hourly worker passes its job budget.
	Context context.Context
	// Stdin is forwarded to refresh commands so interactive sudo can prompt.
	// The hourly worker passes an empty reader.
	Stdin io.Reader
	// Unattended is set only by updates __run-once. Refresh and apply never
	// prompt for elevation; interactive genv upgrade/apply leave this false.
	Unattended bool
	// FullSystem is set by `genv upgrade`, whose OS step upgrades every package
	// on Arch. Tracked packages with an unknown state are then planned too, so
	// that their new versions and service restarts are not missed.
	FullSystem bool
}

type UpgradePlan struct {
	Refresh  []resolver.RefreshAction
	Actions  []resolver.UpgradeAction
	Skipped  []resolver.SkippedPackage
	Warnings []string
}

type Options = UpgradeOptions
type Plan = UpgradePlan

type UpgradeRunOptions struct {
	Plan                UpgradePlan
	Lock                *genvfile.LockFile
	LockPath            string
	Stdin               io.Reader
	Stdout              io.Writer
	Stderr              io.Writer
	ExternalMode        externalpkg.ExecutionMode
	AcknowledgeExternal func(message string) bool
	Unattended          bool
	// SourceRoot is the spec directory, used to resolve relative external
	// publicKeyFile paths (including keys bundled by `genv export`).
	SourceRoot string
}

type UpgradeRunResult struct {
	Plan           UpgradePlan
	Upgraded       []genvfile.LockedPackage
	Skipped        []resolver.SkippedPackage
	Errors         []error
	Failures       []resolver.UpgradeFailure
	LockWriteError error
}

func BuildPlan(opts Options) (Plan, error) {
	return BuildUpgradePlan(opts)
}

func BuildUpgradePlan(opts UpgradeOptions) (UpgradePlan, error) {
	var plan UpgradePlan

	filteredPackages, skippedByFilter, filterWarnings, err := ApplyFilters(opts.Spec, opts.Lock, opts.Filters)
	if err != nil {
		return plan, err
	}
	plan.Warnings = append(plan.Warnings, filterWarnings...)
	packagesByID := packageIndex(opts.Spec)

	var upgradeablePackages []genvfile.LockedPackage
	var externalActions []resolver.UpgradeAction
	var skippedByConstraint []resolver.SkippedPackage
	for _, lp := range filteredPackages {
		pkg := packagesByID[lp.ID]
		if trackedExternal(lp, pkg) {
			latest := ""
			if !opts.Filters.All {
				var err error
				latest, err = externalLatestVersion(context.Background(), pkg)
				if err != nil {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("could not determine external update for %s: %v", lp.ID, err))
					plan.Skipped = append(plan.Skipped, resolver.SkippedPackage{ID: lp.ID, Manager: lp.Manager, Reason: "external update check failed"})
					continue
				}
				state := externalpkg.InspectLocal(context.Background(), pkg, &lp)
				if state.Present && state.Version == latest {
					continue
				}
				if !version.Satisfies(pkg.Version, latest) {
					skippedByConstraint = append(skippedByConstraint, resolver.SkippedPackage{ID: lp.ID, Manager: lp.Manager, Reason: "latest external release does not satisfy version constraint"})
					continue
				}
			}
			pkgCopy := pkg
			externalActions = append(externalActions, resolver.UpgradeAction{LPs: []genvfile.LockedPackage{lp}, Cmd: []string{"external-release"}, External: &pkgCopy, RemoteVersion: latest})
			continue
		}
		if nativeVersionPinned(lp, pkg) {
			skippedByConstraint = append(skippedByConstraint, resolver.SkippedPackage{
				ID:      lp.ID,
				Manager: lp.Manager,
				Reason:  versionConstraintReason,
			})
			continue
		}
		upgradeablePackages = append(upgradeablePackages, lp)
	}

	refresh, keepAll, refreshWarns := resolver.RefreshIndexes(upgradeablePackages, resolver.RefreshOptions{
		Context:    opts.Context,
		Stdin:      opts.Stdin,
		Unattended: opts.Unattended,
	})
	plan.Refresh = refresh
	plan.Warnings = append(plan.Warnings, refreshWarns...)

	if !opts.Filters.All && !adapter.HasCheckupdates() {
		warned := false
		for _, lp := range upgradeablePackages {
			mgr := adapter.ByName(lp.Manager)
			if _, arch := mgr.(adapter.FullSyncUpgrader); !arch || !mgr.Available() {
				continue
			}
			if opts.FullSystem {
				keepAll[lp.Manager] = true
			}
			if !warned {
				warned = true
				plan.Warnings = append(plan.Warnings, "checkupdates (pacman-contrib) is not installed, so new Arch updates cannot be listed")
			}
		}
	}

	if !opts.Filters.All {
		filterable := packagesForOutdated(upgradeablePackages, keepAll)
		filtered, warnings := resolver.FilterOutdated(filterable)
		upgradeablePackages = mergeAfterOutdated(upgradeablePackages, keepAll, filtered)
		plan.Warnings = append(plan.Warnings, warnings...)
	}

	actions, skipped := resolver.PlanUpgrade(upgradeablePackages)
	plan.Actions = append(externalActions, actions...)
	plan.Skipped = append(plan.Skipped, skipped...)
	plan.Skipped = append(plan.Skipped, skippedByFilter...)
	plan.Skipped = append(plan.Skipped, skippedByConstraint...)

	return plan, nil
}

func RunUpgrade(ctx context.Context, opts UpgradeRunOptions) UpgradeRunResult {
	execResult := resolver.ExecuteUpgrade(ctx, opts.Plan.Actions, opts.Stdin, opts.Stdout, opts.Stderr, resolver.ApplyExecutionOptions{
		ExternalMode: opts.ExternalMode, AcknowledgeExternal: opts.AcknowledgeExternal, Unattended: opts.Unattended,
		SourceRoot: opts.SourceRoot,
	})
	execResult.Upgraded = append(execResult.Upgraded, alsoUpgraded(opts, execResult.Upgraded)...)
	applyUpgradedVersions(opts.Lock, execResult.Upgraded)

	result := UpgradeRunResult{
		Plan:     opts.Plan,
		Upgraded: execResult.Upgraded,
		Skipped:  append([]resolver.SkippedPackage(nil), execResult.Skipped...),
		Errors:   append([]error(nil), execResult.Errors...),
		Failures: append([]resolver.UpgradeFailure(nil), execResult.Failures...),
	}
	if opts.LockPath != "" {
		if err := genvfile.WriteLock(opts.LockPath, opts.Lock); err != nil {
			result.LockWriteError = fmt.Errorf("writing lock: %w", err)
		}
	}

	return result
}

// RecordSystemUpgrade adds what the pacman -Syu of the system step changed to
// result and the lock file. The tracked plan may have been empty.
func RecordSystemUpgrade(lf *genvfile.LockFile, lockPath string, result *UpgradeRunResult) {
	changed := archChanges(lf, nil)
	if len(changed) == 0 {
		return
	}
	for _, lp := range changed {
		if i := slices.IndexFunc(result.Upgraded, func(u genvfile.LockedPackage) bool { return u.ID == lp.ID }); i >= 0 {
			result.Upgraded[i] = lp // upgraded twice
		} else {
			result.Upgraded = append(result.Upgraded, lp)
		}
	}
	applyUpgradedVersions(lf, changed)
	if lockPath != "" {
		result.LockWriteError = nil // this write includes the earlier one
		if err := genvfile.WriteLock(lockPath, lf); err != nil {
			result.LockWriteError = fmt.Errorf("writing lock: %w", err)
		}
	}
}

// alsoUpgraded returns tracked Arch packages that a full system upgrade changed
// although the plan did not name them, so that their services are restarted too.
func alsoUpgraded(opts UpgradeRunOptions, upgraded []genvfile.LockedPackage) []genvfile.LockedPackage {
	if opts.Unattended || opts.Lock == nil || !slices.ContainsFunc(opts.Plan.Actions, func(a resolver.UpgradeAction) bool {
		return len(a.Before) > 0 || resolver.FullSystemUpgrade(a.Cmd)
	}) {
		return nil
	}
	return archChanges(opts.Lock, upgraded)
}

// archChanges returns the tracked Arch packages, other than those in upgraded,
// whose installed version is not the recorded one.
func archChanges(lf *genvfile.LockFile, upgraded []genvfile.LockedPackage) (more []genvfile.LockedPackage) {
	versions, err := resolver.CallTimed(adapter.Pacman{}.ListInstalledVersions, resolver.DefaultLiveListTimeout)
	if err != nil {
		return nil
	}
	for _, lp := range lf.Packages {
		if _, arch := adapter.ByName(lp.Manager).(adapter.FullSyncUpgrader); !arch || lp.InstalledVersion == "" {
			continue
		}
		v := versions[lp.PkgName]
		if v == "" || v == lp.InstalledVersion || slices.ContainsFunc(upgraded, func(u genvfile.LockedPackage) bool { return u.ID == lp.ID }) {
			continue
		}
		lp.InstalledVersion = v
		more = append(more, lp)
	}
	return more
}

func packagesForOutdated(packages []genvfile.LockedPackage, keepAll map[string]bool) []genvfile.LockedPackage {
	if len(keepAll) == 0 {
		return packages
	}
	var out []genvfile.LockedPackage
	for _, lp := range packages {
		if !keepAll[lp.Manager] {
			out = append(out, lp)
		}
	}
	return out
}

func mergeAfterOutdated(original []genvfile.LockedPackage, keepAll map[string]bool, filtered []genvfile.LockedPackage) []genvfile.LockedPackage {
	kept := make(map[string]bool, len(filtered))
	for _, lp := range filtered {
		kept[lp.ID] = true
	}
	var out []genvfile.LockedPackage
	for _, lp := range original {
		if keepAll[lp.Manager] || kept[lp.ID] {
			out = append(out, lp)
		}
	}
	return out
}

var externalLatestVersion = func(ctx context.Context, pkg schema.Package) (string, error) {
	return (externalpkg.Engine{Host: externalpkg.CurrentHost()}).LatestVersion(ctx, pkg)
}

func applyUpgradedVersions(lf *genvfile.LockFile, upgraded []genvfile.LockedPackage) {
	if lf == nil {
		return
	}
	lockIndex := make(map[string]int, len(lf.Packages))
	for i, lp := range lf.Packages {
		lockIndex[lp.ID] = i
	}
	for _, u := range upgraded {
		if idx, ok := lockIndex[u.ID]; ok {
			lf.Packages[idx].InstalledVersion = u.InstalledVersion
			if u.External != nil {
				lf.Packages[idx].External = u.External
			}
		}
	}
}
