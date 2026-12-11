package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/lockgate"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
	"github.com/ks1686/genv/internal/service"
	"github.com/ks1686/genv/internal/upgrade"
)

// preflightProcessElevated is the already-privileged check. Tests replace it.
// The sudo probe stays behind resolver.PrivilegeProbe and runs only for --probe-sudo.
var preflightProcessElevated = resolver.ProcessElevated

func updatesPreflightCmd(args []string) int {
	fs := flag.NewFlagSet("updates preflight", flag.ContinueOnError)
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates preflight [flags]")
		fPrintln(os.Stderr)
		fPrintln(os.Stderr, "Show what the scheduled worker would attempt unattended.")
		fPrintln(os.Stderr, "Reads updates.* from the spec. Does not refresh indexes, prompt, or write state.")
		fPrintln(os.Stderr)
		fPrintln(os.Stderr, "flags:")
		fs.PrintDefaults()
	}
	file := fs.String("file", defaultSpecPath(), "path to genv.json")
	lockFile := fs.String("lock-file", "", "path to genv lock file")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON to stdout instead of human-readable text")
	hostFlag := fs.String("host", "", "host name for host-specific records (defaults to $GENV_HOST or os.Hostname())")
	targetFlag := fs.String("target", "", targetFlagHelpWithDefault)
	probeSudo := fs.Bool("probe-sudo", false, "run the scheduler privilege probe (sudo -n true); never prompts")
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() > 0 {
		fprintf(os.Stderr, "genv updates preflight: unexpected argument %q\nPreflight reads filters from the updates block in the spec.\n", fs.Arg(0))
		return exitUsage
	}

	lockPath := lockPathForSpec(*file, *lockFile)
	// The scheduled worker reads the base spec. Named profiles can replace
	// updates.*, and the timer does not merge them.
	f, err := genvfile.Read(*file)
	if err != nil {
		return updatesPreflightReadSpecError(*file, *jsonOut, err)
	}
	// Legacy host filtering drops the top-level updates block. The worker reads
	// that block before materialize; preflight keeps the same copy.
	updatesCfg := f.Updates
	f, activeTarget, code := materializeSpecForCommand("updates preflight", *file, f, *hostFlag, *targetFlag)
	if code != exitOK {
		return code
	}
	if f.Updates == nil {
		f.Updates = updatesCfg
	}
	if _, _, cfgErr := parseEnabledUpdatesConfig(f); cfgErr != nil {
		return updatesPreflightConfigError(*jsonOut, cfgErr)
	}

	var lf *genvfile.LockFile
	if _, statErr := os.Stat(lockPath); statErr != nil {
		if !os.IsNotExist(statErr) {
			return updatesPreflightReadLockError(*jsonOut, statErr)
		}
	} else {
		lf, err = genvfile.ReadLock(lockPath)
		if err != nil {
			return updatesPreflightReadLockError(*jsonOut, err)
		}
	}
	if lf != nil && schema.IsPortableVersion(f.SchemaVersion) {
		// Same foreign-lock refusal as __run-once, without Detect().
		// Detect runs every adapter's Available, including toolchain probes.
		// forceNew stays false, so the lock is not backed up or replaced.
		decision := lockgate.CheckStrict(lf, activeTarget, runtime.GOOS, nil)
		if decision.Foreign {
			fprintf(os.Stderr, "genv updates preflight: foreign lock refused: %s\n", decision.Reason)
			fprintf(os.Stderr, "Back up or remove %s and rerun.\n", lockPath)
			return exitLogic
		}
	}

	header := collectPreflightHeader(*file, lockPath, activeTarget, f)
	header.privilege = preflightPrivilege(*probeSudo)
	sock, reachable, helperNote := probeHelperReachable(context.Background())
	header.helper = &output.PreflightHelper{
		Reachable: reachable,
		Socket:    redactPreflight(sock),
		Note:      redactPreflight(helperNote),
	}
	filters := updatesWorkerFilters(f.Updates)
	report := upgrade.BuildPreflight(upgrade.PreflightOptions{
		Spec:      f,
		Lock:      lf,
		Filters:   filters,
		Privilege: header.privilege,
	})
	applyPreflightServiceDeferrals(f.Services, &report)
	if header.statusErr != "" {
		report.Warnings = append(report.Warnings, "could not read scheduler status: "+header.statusErr)
	}

	result := preflightResult(header, filters, report)
	if len(result.Errors) > 0 {
		if *jsonOut {
			if err := output.Write(os.Stdout, output.Envelope{
				Version: output.SchemaVersion,
				Command: "updates preflight",
				OK:      false,
				Errors:  result.Errors,
			}); err != nil {
				return exitIO
			}
			return exitUsage
		}
		for _, errText := range result.Errors {
			fprintf(os.Stderr, "genv updates preflight: %s\n", errText)
		}
		return exitUsage
	}
	if *jsonOut {
		return writeJSON(os.Stdout, output.Envelope{
			Version: output.SchemaVersion,
			Command: "updates preflight",
			OK:      true,
			Data:    result,
		})
	}
	printPreflightHuman(os.Stdout, result)
	return exitOK
}

func updatesPreflightConfigError(jsonOut bool, err error) int {
	msg := redactPreflight(err.Error())
	if jsonOut {
		if werr := output.Write(os.Stdout, output.Envelope{
			Version: output.SchemaVersion,
			Command: "updates preflight",
			OK:      false,
			Errors:  []string{msg},
		}); werr != nil {
			return exitIO
		}
		return exitValidation
	}
	fprintf(os.Stderr, "genv updates preflight: %s\n", msg)
	fprintf(os.Stderr, "genv updates preflight: the scheduled worker would not run\n")
	return exitValidation
}

func updatesPreflightReadSpecError(file string, jsonOut bool, err error) int {
	if jsonOut {
		return writeJSON(os.Stdout, output.Envelope{Version: output.SchemaVersion, Command: "updates preflight", OK: false, Errors: []string{redactPreflight(err.Error())}})
	}
	if errors.Is(err, genvfile.ErrNotFound) {
		fprintf(os.Stderr, "genv updates preflight: %s not found: run 'genv init' to create one\n", file)
		return exitIO
	}
	fprintf(os.Stderr, "genv updates preflight: %v\n", err)
	if errors.Is(err, genvfile.ErrInvalidFile) {
		return exitValidation
	}
	return exitIO
}

func updatesPreflightReadLockError(jsonOut bool, err error) int {
	if jsonOut {
		_ = writeJSON(os.Stdout, output.Envelope{Version: output.SchemaVersion, Command: "updates preflight", OK: false, Errors: []string{redactPreflight(err.Error())}})
		return exitIO
	}
	fprintf(os.Stderr, "genv updates preflight: reading lock: %s\n", redactPreflight(err.Error()))
	return exitIO
}

func preflightPrivilege(probe bool) upgrade.PrivilegeState {
	if preflightProcessElevated() {
		return upgrade.PrivilegeAvailable
	}
	if !probe {
		if runtime.GOOS == "windows" {
			return upgrade.PrivilegeUnavailable
		}
		return upgrade.PrivilegeUnknown
	}
	if resolver.PrivilegeProbe() {
		return upgrade.PrivilegeAvailable
	}
	return upgrade.PrivilegeUnavailable
}

func updatesSupervisorKind() string {
	switch {
	case service.IsSystemdAvailable():
		return "systemd"
	case service.IsLaunchdAvailable():
		return "launchd"
	case service.IsSchtasksAvailable():
		return "schtasks"
	default:
		return "none"
	}
}

type preflightHeader struct {
	specPath   string
	lockPath   string
	target     string
	userName   string
	euid       string
	supervisor string
	registered bool
	enabled    bool
	executing  bool
	interval   string
	mode       string
	notify     bool
	detail     string
	note       string
	privilege  upgrade.PrivilegeState
	helper     *output.PreflightHelper
	statusErr  string
}

func collectPreflightHeader(specPath, lockPath, target string, f *schema.GenvFile) preflightHeader {
	header := preflightHeader{
		specPath:   specPath,
		lockPath:   lockPath,
		target:     target,
		userName:   "unknown",
		euid:       resolver.ElevationIdentity(),
		supervisor: updatesSupervisorKind(),
		interval:   "unset",
		mode:       "check-only",
		note:       "a registered check-only timer does not upgrade anything",
	}
	if current, err := user.Current(); err == nil && current != nil && current.Username != "" {
		header.userName = current.Username
	}
	if f != nil && f.Updates != nil {
		header.enabled = f.Updates.Enabled
		header.notify = f.Updates.Notify
		if f.Updates.Interval != "" {
			header.interval = f.Updates.Interval
		}
		if f.Updates.AutoApply {
			header.mode = "autoApply"
			header.note = "autoApply is enabled; eligible rows are what the worker would attempt; this report did not check for updates and did not apply any"
		}
	}
	statusCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := newUpdatesSupervisor().Status(statusCtx, updatesServiceName)
	if err != nil {
		header.statusErr = err.Error()
	} else {
		header.registered = status.Registered
		header.executing = status.Executing
		header.detail = status.Detail
	}
	return header
}

func applyPreflightServiceDeferrals(services map[string]schema.Service, report *upgrade.PreflightReport) {
	if report == nil || len(services) == 0 {
		return
	}
	index := make(map[string]int)
	var actions []resolver.UpgradeAction
	for i, row := range report.Rows {
		if row.Verdict != upgrade.VerdictEligible {
			continue
		}
		index[row.ID] = i
		actions = append(actions, resolver.UpgradeAction{
			LPs: []genvfile.LockedPackage{{ID: row.ID}},
		})
	}
	deferred := backgroundUpgradeDeferrals(services, upgrade.UpgradePlan{Actions: actions})
	for _, id := range deferred {
		i, ok := index[id]
		if !ok {
			continue
		}
		report.Rows[i].Verdict = upgrade.VerdictDeferred
		report.Rows[i].Reason = "watched service needs an interactive restart or health check"
		report.Rows[i].NextStep = "run genv upgrade from an interactive terminal so the service can be restarted and checked"
	}
}

func preflightResult(header preflightHeader, filters output.UpgradeFilters, report upgrade.PreflightReport) output.PreflightResult {
	rows := make([]output.PreflightRowOut, 0, len(report.Rows))
	summary := output.PreflightSummary{}
	for _, row := range report.Rows {
		switch row.Verdict {
		case upgrade.VerdictEligible:
			summary.Eligible++
		case upgrade.VerdictDeferred:
			summary.Deferred++
		case upgrade.VerdictExcluded:
			summary.Excluded++
		case upgrade.VerdictUnknown:
			summary.Unknown++
		}
		rows = append(rows, output.PreflightRowOut{
			ID:       redactPreflight(row.ID),
			Manager:  redactPreflight(row.Manager),
			Scope:    row.Scope,
			Verdict:  string(row.Verdict),
			Update:   row.Update,
			Reason:   redactPreflight(row.Reason),
			NextStep: redactPreflight(row.NextStep),
		})
	}
	refresh := make([]output.PreflightRefresh, 0, len(report.Refresh))
	for _, note := range report.Refresh {
		refresh = append(refresh, output.PreflightRefresh{
			Manager: note.Manager,
			Verdict: string(note.Verdict),
			Reason:  redactPreflight(note.Reason),
		})
	}
	warnings := make([]string, 0, len(report.Warnings))
	for _, warning := range report.Warnings {
		warnings = append(warnings, redactPreflight(warning))
	}
	errs := make([]string, 0, len(report.Errors))
	for _, errText := range report.Errors {
		errs = append(errs, redactPreflight(preflightFilterError(errText)))
	}
	target := header.target
	if target == "" {
		target = "unset"
	}
	return output.PreflightResult{
		SpecPath: redactPreflight(header.specPath),
		LockPath: redactPreflight(header.lockPath),
		Target:   target,
		Identity: output.PreflightIdentity{
			User:       redactPreflight(header.userName),
			Euid:       header.euid,
			Supervisor: header.supervisor,
		},
		Scheduler: output.PreflightScheduler{
			Registered: header.registered,
			Enabled:    header.enabled,
			Executing:  header.executing,
			Interval:   header.interval,
			Mode:       header.mode,
			Notify:     header.notify,
			Detail:     redactPreflight(header.detail),
		},
		Filters:   redactPreflightFilters(filters),
		Privilege: string(header.privilege),
		Helper:    header.helper,
		Scope:     upgrade.ScopeTracked,
		ScopeNote: upgrade.ScopeNote,
		Update:    upgrade.UpdateNotChecked,
		Note:      redactPreflight(header.note),
		Rows:      rows,
		Refresh:   refresh,
		Summary:   summary,
		Warnings:  warnings,
		Errors:    errs,
	}
}

func redactPreflightFilters(in output.UpgradeFilters) output.UpgradeFilters {
	return output.UpgradeFilters{
		Only:         redactPreflightList(in.Only),
		Skip:         redactPreflightList(in.Skip),
		OnlyManager:  redactPreflightList(in.OnlyManager),
		SkipManager:  redactPreflightList(in.SkipManager),
		HooksSkipped: in.HooksSkipped,
		All:          in.All,
	}
}

func redactPreflightList(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = redactPreflight(value)
	}
	return out
}

func preflightFilterError(text string) string {
	text = strings.ReplaceAll(text, "--only-manager", "updates.onlyManagers")
	text = strings.ReplaceAll(text, "--skip-manager", "updates.skipManagers")
	return text
}

func redactPreflight(text string) string {
	return sanitizeAndBoundUpdatesDiagnostic(text, updatesDiagnosticLimit)
}

func printPreflightHuman(w io.Writer, result output.PreflightResult) {
	fPrintln(w, "updates preflight for tracked packages only")
	fprintf(w, "update: %s\n", result.Update)
	fprintf(w, "spec: %s\n", result.SpecPath)
	fprintf(w, "lock: %s\n", result.LockPath)
	fprintf(w, "target: %s\n", result.Target)
	fprintf(w, "identity: user=%s euid=%s supervisor=%s\n", result.Identity.User, result.Identity.Euid, result.Identity.Supervisor)
	fprintf(w, "privilege: %s\n", result.Privilege)
	if result.Helper != nil {
		fprintf(w, "helper: reachable=%t", result.Helper.Reachable)
		if result.Helper.Socket != "" {
			fprintf(w, " socket=%s", result.Helper.Socket)
		}
		fPrintln(w)
		if result.Helper.Note != "" {
			fPrintln(w, result.Helper.Note)
		}
	}
	fprintf(w, "scheduler: registered=%t enabled=%t executing=%t interval=%s mode=%s notify=%t\n",
		result.Scheduler.Registered, result.Scheduler.Enabled, result.Scheduler.Executing, result.Scheduler.Interval, result.Scheduler.Mode, result.Scheduler.Notify)
	fprintf(w, "filters: only=%s skip=%s onlyManagers=%s skipManagers=%s\n",
		joinOrDash(result.Filters.Only), joinOrDash(result.Filters.Skip), joinOrDash(result.Filters.OnlyManager), joinOrDash(result.Filters.SkipManager))
	fprintf(w, "scope: %s\n", result.Scope)
	fPrintln(w, result.ScopeNote)
	fPrintln(w, result.Note)
	fPrintln(w)
	if len(result.Warnings) > 0 {
		fPrintln(w, "warnings:")
		for _, warning := range result.Warnings {
			fprintf(w, "  %s\n", warning)
		}
		fPrintln(w)
	}
	printPreflightGroup(w, "eligible", upgrade.VerdictEligible, result.Rows)
	printPreflightGroup(w, "deferred", upgrade.VerdictDeferred, result.Rows)
	printPreflightGroup(w, "excluded", upgrade.VerdictExcluded, result.Rows)
	printPreflightGroup(w, "unknown", upgrade.VerdictUnknown, result.Rows)
	if len(result.Refresh) > 0 {
		fPrintln(w, "refresh:")
		for _, note := range result.Refresh {
			fprintf(w, "  %s  %s  %s\n", note.Manager, note.Verdict, note.Reason)
		}
		fPrintln(w)
	}
	fprintf(w, "summary: eligible=%d deferred=%d excluded=%d unknown=%d\n",
		result.Summary.Eligible, result.Summary.Deferred, result.Summary.Excluded, result.Summary.Unknown)
}

func printPreflightGroup(w io.Writer, title string, verdict upgrade.Verdict, rows []output.PreflightRowOut) {
	var matched []output.PreflightRowOut
	for _, row := range rows {
		if row.Verdict == string(verdict) {
			matched = append(matched, row)
		}
	}
	if len(matched) == 0 {
		return
	}
	fprintf(w, "%s:\n", title)
	for _, row := range matched {
		fprintf(w, "  %s  manager=%s  scope=%s  update: %s\n", row.ID, row.Manager, row.Scope, row.Update)
		fprintf(w, "    reason: %s\n", row.Reason)
		if row.NextStep != "" {
			fprintf(w, "    next: %s\n", row.NextStep)
		}
	}
	fPrintln(w)
}

func joinOrDash(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ",")
}
