package upgrade

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/ks1686/genv/internal/adapter"
	externalpkg "github.com/ks1686/genv/internal/external"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

// Verdict is the unattended decision for one tracked package.
// It describes what the scheduled worker would do, not whether an update exists.
type Verdict string

const (
	// VerdictEligible means the worker would attempt the package unattended.
	VerdictEligible Verdict = "eligible"
	// VerdictDeferred means the worker would skip the package.
	VerdictDeferred Verdict = "deferred"
	// VerdictExcluded means updates filters or a version pin leave it out.
	VerdictExcluded Verdict = "excluded"
	// VerdictUnknown means the decision needs a mutation, the network, or elevation.
	VerdictUnknown Verdict = "unknown"
)

const (
	// ScopeTracked is the only scope preflight reports. The timer does not
	// grow OS or firmware steps.
	ScopeTracked = "tracked"
	// UpdateNotChecked is on every row. Preflight never asks if a newer version exists.
	UpdateNotChecked = "not checked"
	// ScopeNote states the timer boundary in human and JSON output.
	ScopeNote = "OS and firmware maintenance are out of scope for the timer"
)

// PrivilegeState is injected by the command. BuildPreflight does not probe.
type PrivilegeState string

const (
	PrivilegeAvailable   PrivilegeState = "available"
	PrivilegeUnavailable PrivilegeState = "unavailable"
	PrivilegeUnknown     PrivilegeState = "unknown"
)

// PreflightRow is one tracked package (spec intersect lock).
type PreflightRow struct {
	ID       string
	Manager  string
	Scope    string
	Verdict  Verdict
	Update   string
	Reason   string
	NextStep string
}

// RefreshNote is an index refresh the worker would run or skip.
// A deferred refresh means the worker skips the command and still considers
// that manager's packages. A failed refresh is the path that marks keep-all;
// an elevation skip does not.
type RefreshNote struct {
	Manager string
	Verdict Verdict
	Reason  string
}

// PreflightOptions is the pure input to BuildPreflight.
type PreflightOptions struct {
	Spec      *schema.GenvFile
	Lock      *genvfile.LockFile
	Filters   output.UpgradeFilters
	Privilege PrivilegeState
}

// PreflightReport is the pure result. Errors are a list, not a verdict.
type PreflightReport struct {
	Rows     []PreflightRow
	Refresh  []RefreshNote
	Warnings []string
	Errors   []string
}

// BuildPreflight classifies tracked packages the way the unattended worker
// would, without executing a refresh, querying a manager, or touching the network.
func BuildPreflight(opts PreflightOptions) PreflightReport {
	var report PreflightReport
	if opts.Spec == nil {
		report.Errors = append(report.Errors, "spec is nil")
		return report
	}
	if opts.Lock == nil {
		report.Warnings = append(report.Warnings, "no lock file: nothing tracked")
		return report
	}

	kept, skipped, warnings, err := ApplyFilters(opts.Spec, opts.Lock, opts.Filters)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return report
	}
	for _, warning := range warnings {
		report.Warnings = append(report.Warnings, specFilterWarning(warning))
	}

	bySpec := packageIndex(opts.Spec)
	locked := make(map[string]bool, len(opts.Lock.Packages))
	for _, lp := range opts.Lock.Packages {
		locked[lp.ID] = true
	}
	for _, pkg := range opts.Spec.Packages {
		if !locked[pkg.ID] {
			report.Warnings = append(report.Warnings, fmt.Sprintf("spec package %q is not in the lock and is not tracked", pkg.ID))
		}
	}

	decision := make(map[string]PreflightRow, len(kept)+len(skipped))
	for _, sk := range skipped {
		decision[sk.ID] = PreflightRow{
			ID:       sk.ID,
			Manager:  sk.Manager,
			Scope:    ScopeTracked,
			Verdict:  VerdictExcluded,
			Update:   UpdateNotChecked,
			Reason:   specFilterReason(sk.Reason),
			NextStep: "edit the updates filters in the spec if this package should be considered",
		}
	}

	var refreshCandidates []genvfile.LockedPackage
	for _, lp := range kept {
		row, refresh := classifyKept(lp, bySpec[lp.ID], opts.Privilege)
		decision[lp.ID] = row
		if refresh {
			refreshCandidates = append(refreshCandidates, lp)
		}
	}

	seen := make(map[string]bool, len(decision))
	for _, lp := range opts.Lock.Packages {
		row, ok := decision[lp.ID]
		if !ok || seen[lp.ID] {
			continue
		}
		seen[lp.ID] = true
		report.Rows = append(report.Rows, row)
	}
	report.Refresh = refreshNotes(refreshCandidates, opts.Privilege)
	return report
}

func classifyKept(lp genvfile.LockedPackage, pkg schema.Package, priv PrivilegeState) (PreflightRow, bool) {
	row := newPreflightRow(lp)
	if trackedExternal(lp, pkg) {
		return classifyExternal(row, pkg), false
	}
	if nativeVersionPinned(lp, pkg) {
		row.Verdict = VerdictExcluded
		row.Reason = versionConstraintReason
		row.NextStep = "choose an explicit compatible target in the spec"
		return row, false
	}
	return classifyNative(row, lp, priv), true
}

func classifyNative(row PreflightRow, lp genvfile.LockedPackage, priv PrivilegeState) PreflightRow {
	mgr := adapter.ByName(lp.Manager)
	if mgr == nil {
		row.Verdict = VerdictDeferred
		row.Reason = "manager not installed"
		row.NextStep = "install the package manager before the worker can consider this package"
		return row
	}
	// pip-user and krew prove usability by running the toolchain. Preflight
	// only looks up the binary and leaves the probe for a real run.
	if bin, probe := availabilityProbeBinary(mgr.Name()); probe {
		if _, err := exec.LookPath(bin); err != nil {
			row.Verdict = VerdictDeferred
			row.Reason = "manager not installed"
			row.NextStep = "install the package manager before the worker can consider this package"
			return row
		}
		row.Verdict = VerdictUnknown
		row.Reason = "manager usability is not probed by preflight"
		row.NextStep = "confirm the toolchain works, then re-run preflight"
		return row
	}
	if !mgr.Available() {
		row.Verdict = VerdictDeferred
		row.Reason = "manager not installed"
		row.NextStep = "install the package manager before the worker can consider this package"
		return row
	}
	if resolver.FullSystemUpgrade(mgr.PlanUpgrade(lp.PkgName)) {
		row.Verdict = VerdictDeferred
		row.Reason = "Arch needs a full system upgrade, which the worker leaves to the opt-in helper"
		row.NextStep = "run genv upgrade in a terminal, or enable the helper with system.enabled"
		return row
	}
	if resolver.RequiresElevationUnattended(mgr.PlanUpgrade(lp.PkgName)) {
		return applyPrivilege(row, priv, "package upgrade")
	}
	row.Verdict = VerdictEligible
	row.Reason = "worker would attempt this package unattended"
	row.NextStep = "no action from this report; an update was not checked"
	return row
}

func classifyExternal(row PreflightRow, pkg schema.Package) PreflightRow {
	policy := externalpkg.BackgroundPolicy(pkg, externalpkg.CurrentHost())
	switch {
	case policy.Deferred:
		row.Verdict = VerdictDeferred
		row.Reason = policy.Reason
		row.NextStep = nextStepForExternalRefusal(policy.Reason)
		return row
	case policy.Unknown:
		row.Verdict = VerdictUnknown
		row.Reason = policy.Reason
		row.NextStep = "declare exactly one platform recipe for this host"
		return row
	case len(policy.SystemDestinations) > 0:
		row = classifySystemExternal(row, policy)
		if row.Verdict != VerdictEligible {
			return row
		}
	default:
		row.Verdict = VerdictEligible
		row.Reason = "worker would attempt this user-scope external package unattended; " + policy.RuntimeNote
		row.NextStep = "no action from this report; the latest release was not checked"
	}
	if pkg.Version != "" && row.Verdict == VerdictEligible {
		row.Verdict = VerdictUnknown
		row.Reason = "version constraint is checked against the latest release at run time"
		row.NextStep = "the version constraint is applied when a run can see the latest release; this report did not look"
	}
	return row
}

// classifySystemExternal decides a system-scope direct or archive write.
// Passwordless sudo does not make the write eligible: the unattended installer
// refuses to elevate and skips the package when the destination is not already
// writable.
func classifySystemExternal(row PreflightRow, policy externalpkg.StaticBackground) PreflightRow {
	blocked := false
	unresolved := false
	for _, dest := range policy.SystemDestinations {
		needs, err := externalpkg.SystemWriteNeedsElevation(dest)
		if err != nil {
			unresolved = true
			continue
		}
		if needs {
			blocked = true
		}
	}
	switch {
	case blocked:
		row.Verdict = VerdictDeferred
		row.Reason = resolver.UnattendedElevationReason + "; unattended external installs do not sudo the staging write"
		row.NextStep = "run genv upgrade from an interactive terminal"
	case unresolved:
		row.Verdict = VerdictUnknown
		row.Reason = "system-scope destination could not be resolved"
		row.NextStep = "use an absolute or home-relative destination"
	default:
		row.Verdict = VerdictEligible
		row.Reason = "worker would attempt this system-scope external package unattended; " + policy.RuntimeNote
		row.NextStep = "no action from this report; the latest release was not checked"
	}
	return row
}

func applyPrivilege(row PreflightRow, priv PrivilegeState, what string) PreflightRow {
	switch priv {
	case PrivilegeAvailable:
		row.Verdict = VerdictEligible
		row.Reason = "worker would attempt this " + what + " unattended"
		row.NextStep = "no action from this report; an update was not checked"
	case PrivilegeUnavailable:
		row.Verdict = VerdictDeferred
		row.Reason = resolver.UnattendedElevationReason + "; privilege unavailable"
		row.NextStep = "run genv upgrade from an interactive terminal"
	default:
		row.Verdict = VerdictUnknown
		row.Reason = "needs sudo -n probe; re-run with --probe-sudo"
		row.NextStep = "re-run: genv updates preflight --probe-sudo"
	}
	return row
}

func refreshNotes(packages []genvfile.LockedPackage, priv PrivilegeState) []RefreshNote {
	seen := make(map[string]bool)
	var notes []RefreshNote
	for _, lp := range packages {
		if seen[lp.Manager] {
			continue
		}
		seen[lp.Manager] = true
		mgr := adapter.ByName(lp.Manager)
		if mgr == nil {
			continue
		}
		refresher, ok := mgr.(adapter.IndexRefresher)
		if !ok {
			continue
		}
		if _, probe := availabilityProbeBinary(mgr.Name()); probe {
			continue
		}
		if !mgr.Available() {
			notes = append(notes, RefreshNote{
				Manager: lp.Manager,
				Verdict: VerdictDeferred,
				Reason:  "manager not installed; index refresh is not run",
			})
			continue
		}
		cmd := refresher.PlanRefresh()
		if len(cmd) == 0 {
			continue
		}
		note := RefreshNote{Manager: lp.Manager}
		if !resolver.RequiresElevationUnattended(cmd) {
			note.Verdict = VerdictEligible
			note.Reason = "worker would refresh this index unattended"
			notes = append(notes, note)
			continue
		}
		switch priv {
		case PrivilegeAvailable:
			note.Verdict = VerdictEligible
			note.Reason = "worker would refresh this index unattended"
		case PrivilegeUnavailable:
			note.Verdict = VerdictDeferred
			note.Reason = "worker skips this index refresh because it needs elevation and still considers this manager's packages"
		default:
			note.Verdict = VerdictUnknown
			note.Reason = "needs sudo -n probe; re-run with --probe-sudo"
		}
		notes = append(notes, note)
	}
	return notes
}

func availabilityProbeBinary(manager string) (string, bool) {
	switch manager {
	case "pip-user":
		return "python3", true
	case "krew":
		return "kubectl", true
	default:
		return "", false
	}
}

func nextStepForExternalRefusal(reason string) string {
	switch {
	case strings.Contains(reason, "allowBackgroundExecution"):
		return "set allowBackgroundExecution on the recipe if unattended script execution is acceptable"
	case strings.Contains(reason, "interactive acknowledgement"):
		return "add a verify entry, or run genv upgrade from an interactive terminal"
	case strings.Contains(reason, "insecure HTTP"):
		return "use an https artifact URL"
	case strings.Contains(reason, "outside home"):
		return "move the destination under the home directory, or declare scope system"
	default:
		return "run genv upgrade from an interactive terminal"
	}
}

func newPreflightRow(lp genvfile.LockedPackage) PreflightRow {
	return PreflightRow{
		ID:      lp.ID,
		Manager: lp.Manager,
		Scope:   ScopeTracked,
		Update:  UpdateNotChecked,
	}
}

func specFilterReason(reason string) string {
	switch reason {
	case "excluded by --only":
		return "excluded by updates.only"
	case "excluded by --skip":
		return "excluded by updates.skip"
	case "excluded by --only-manager":
		return "excluded by updates.onlyManagers"
	case "excluded by --skip-manager":
		return "excluded by updates.skipManagers"
	default:
		return reason
	}
}

func specFilterWarning(warning string) string {
	warning = strings.ReplaceAll(warning, "--only filter", "updates.only")
	warning = strings.ReplaceAll(warning, "--skip filter", "updates.skip")
	return warning
}
