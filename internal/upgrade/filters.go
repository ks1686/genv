package upgrade

import (
	"fmt"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

// versionConstraintReason is the skip text for a native package whose spec
// version is a pin. BuildUpgradePlan and preflight share it so a pin cannot
// be described two different ways.
const versionConstraintReason = "version-constrained package requires an explicit compatible target"

// ApplyFilters resolves only/skip/only-manager/skip-manager against the
// packages that are both in the spec and the lock. BuildUpgradePlan and
// preflight both call it, so the scheduled worker and `genv updates preflight`
// cannot drift. The returned reasons still use the planner's --only / --skip
// wording; preflight rewrites those for the spec fields it reads.
func ApplyFilters(spec *schema.GenvFile, lock *genvfile.LockFile, filters output.UpgradeFilters) (kept []genvfile.LockedPackage, skipped []resolver.SkippedPackage, warnings []string, err error) {
	if spec == nil {
		return nil, nil, nil, fmt.Errorf("spec is nil")
	}
	if lock == nil {
		return nil, nil, nil, fmt.Errorf("lock is nil")
	}

	for _, m := range filters.OnlyManager {
		if !schema.KnownManagers[m] {
			return nil, nil, nil, fmt.Errorf("unknown manager %q in --only-manager", m)
		}
	}
	for _, m := range filters.SkipManager {
		if !schema.KnownManagers[m] {
			return nil, nil, nil, fmt.Errorf("unknown manager %q in --skip-manager", m)
		}
	}

	packagesByID := packageIndex(spec)
	var allowedPackages []genvfile.LockedPackage
	for _, lp := range lock.Packages {
		if _, ok := packagesByID[lp.ID]; ok {
			allowedPackages = append(allowedPackages, lp)
		}
	}

	onlySet := make(map[string]bool)
	for _, o := range filters.Only {
		onlySet[o] = true
	}
	skipSet := make(map[string]bool)
	for _, s := range filters.Skip {
		skipSet[s] = true
	}
	onlyMgrSet := make(map[string]bool)
	for _, m := range filters.OnlyManager {
		onlyMgrSet[m] = true
	}
	skipMgrSet := make(map[string]bool)
	for _, m := range filters.SkipManager {
		skipMgrSet[m] = true
	}

	matchedOnly := make(map[string]bool)
	matchedSkip := make(map[string]bool)

	for _, lp := range allowedPackages {
		if len(onlyMgrSet) > 0 && !onlyMgrSet[lp.Manager] {
			skipped = append(skipped, resolver.SkippedPackage{
				ID:      lp.ID,
				Manager: lp.Manager,
				Reason:  "excluded by --only-manager",
			})
			continue
		}
		if len(onlyMgrSet) == 0 && skipMgrSet[lp.Manager] {
			skipped = append(skipped, resolver.SkippedPackage{
				ID:      lp.ID,
				Manager: lp.Manager,
				Reason:  "excluded by --skip-manager",
			})
			continue
		}

		isOnly := onlySet[lp.ID] || onlySet[lp.PkgName]
		isSkip := skipSet[lp.ID] || skipSet[lp.PkgName]

		if isOnly {
			if onlySet[lp.ID] {
				matchedOnly[lp.ID] = true
			}
			if onlySet[lp.PkgName] {
				matchedOnly[lp.PkgName] = true
			}
		}
		if isSkip {
			if skipSet[lp.ID] {
				matchedSkip[lp.ID] = true
			}
			if skipSet[lp.PkgName] {
				matchedSkip[lp.PkgName] = true
			}
		}

		if len(onlySet) > 0 && !isOnly {
			skipped = append(skipped, resolver.SkippedPackage{
				ID:      lp.ID,
				Manager: lp.Manager,
				Reason:  "excluded by --only",
			})
			continue
		}
		if len(onlySet) == 0 && isSkip {
			skipped = append(skipped, resolver.SkippedPackage{
				ID:      lp.ID,
				Manager: lp.Manager,
				Reason:  "excluded by --skip",
			})
			continue
		}

		kept = append(kept, lp)
	}

	for _, o := range filters.Only {
		if !matchedOnly[o] {
			warnings = append(warnings, fmt.Sprintf("config-drift: --only filter %q matched no tracked packages", o))
		}
	}
	for _, s := range filters.Skip {
		if !matchedSkip[s] {
			warnings = append(warnings, fmt.Sprintf("config-drift: --skip filter %q matched no tracked packages", s))
		}
	}
	return kept, skipped, warnings, nil
}

func packageIndex(spec *schema.GenvFile) map[string]schema.Package {
	if spec == nil {
		return map[string]schema.Package{}
	}
	out := make(map[string]schema.Package, len(spec.Packages))
	for _, p := range spec.Packages {
		out[p.ID] = p
	}
	return out
}

func trackedExternal(lp genvfile.LockedPackage, pkg schema.Package) bool {
	return lp.Manager == "external" && pkg.External != nil
}

// nativeVersionPinned reports a spec version pin on a package a native
// manager would upgrade. External recipes are not pinned here: their
// constraint is compared with a remote latest version, which preflight
// refuses to fetch.
// VersionPinned reports whether the spec holds a native package at a version.
func VersionPinned(lp genvfile.LockedPackage, pkg schema.Package) bool {
	return nativeVersionPinned(lp, pkg)
}

func nativeVersionPinned(lp genvfile.LockedPackage, pkg schema.Package) bool {
	return !trackedExternal(lp, pkg) && pkg.Version != ""
}
