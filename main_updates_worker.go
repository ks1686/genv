package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	externalpkg "github.com/ks1686/genv/internal/external"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
	"github.com/ks1686/genv/internal/service"
	"github.com/ks1686/genv/internal/upgrade"
)

var (
	updatesBuildPlan  = upgrade.BuildUpgradePlan
	updatesRunUpgrade = upgrade.RunUpgrade
	updatesLookPath   = exec.LookPath
)

// updatesShutdownGrace is how long the one-shot worker waits for an in-flight
// upgrade to settle after the job budget expires, before exiting. Var so
// tests can shorten it.
var updatesShutdownGrace = 30 * time.Second

// updatesJobTimeout returns the wall-clock budget for a scheduled run. Var so
// tests can shorten the 60s–300s production range.
var updatesJobTimeout = func(interval time.Duration) time.Duration {
	return service.ScheduledJobTimeOut(interval) - updatesShutdownReserve(interval)
}

// updatesShutdownReserve is the end of the supervisor's budget that a run leaves
// free, so it can wait for a package manager and exit before it is killed.
func updatesShutdownReserve(interval time.Duration) time.Duration {
	return min(45*time.Second, service.ScheduledJobTimeOut(interval)/4)
}

// mergeUpgraded joins upgrade results and keeps the latest one for each package.
func mergeUpgraded(lists ...[]genvfile.LockedPackage) []genvfile.LockedPackage {
	var out []genvfile.LockedPackage
	for _, lp := range slices.Concat(lists...) {
		if i := slices.IndexFunc(out, func(o genvfile.LockedPackage) bool { return o.ID == lp.ID }); i >= 0 {
			out[i] = lp
			continue
		}
		out = append(out, lp)
	}
	return out
}

func updatesRunOnceCmd(args []string) int {
	fs := flag.NewFlagSet("updates __run-once", flag.ContinueOnError)
	file := fs.String("file", defaultSpecPath(), "path to genv.json")
	lockFile := fs.String("lock-file", "", "path to genv lock file")
	hostFlag := fs.String("host", "", "host name for host-specific records")
	targetFlag := fs.String("target", "", targetFlagHelp)
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	logger, closeLog, err := updatesLogger()
	if err != nil {
		fPrintln(os.Stderr, "genv updates: audit log unavailable")
		return exitIO
	}
	defer closeLog()
	// Runs before closeLog (defers are LIFO): gives any in-flight desktop
	// notification a bounded chance to finish logging against the file.
	// Each notifier goroutine self-bounds via its own 3s command timeout,
	// so this cannot hang the worker.
	defer updatesNotifyWG.Wait()
	f, err := genvfile.Read(*file)
	if err != nil {
		logger.Warn("updates.check.config", slog.Any("err", err))
		return exitValidation
	}
	cfg, interval, cfgErr := parseEnabledUpdatesConfig(f)
	if cfgErr != nil {
		logger.Warn("updates.check.config", slog.Any("err", cfgErr))
		return exitValidation
	}
	ctx, cancel := context.WithTimeout(context.Background(), updatesJobTimeout(interval))
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- updatesRunOnceBody(ctx, logger, f, cfg, interval, *file, *lockFile, *hostFlag, *targetFlag)
	}()
	select {
	case code := <-done:
		return code
	case <-ctx.Done():
		// Prefer a late completion over a false timeout when both are ready.
		select {
		case code := <-done:
			return code
		default:
		}
		logger.Warn("updates.check.timeout", slog.Duration("timeout", updatesJobTimeout(interval)), slog.Any("err", ctx.Err()))
		// Give the in-flight run a short grace period to finish its current
		// package-manager transaction and settle the lock. Exiting while a
		// subprocess is mid-upgrade kills it (half-installed packages); the
		// grace stays well under the supervisor's own SIGTERM budget.
		graceCtx, graceCancel := context.WithTimeout(context.Background(), min(updatesShutdownGrace, updatesShutdownReserve(interval)*2/3))
		defer graceCancel()
		select {
		case code := <-done:
			return code
		case <-graceCtx.Done():
			logger.Warn("updates.check.shutdown_grace_expired", slog.Duration("grace", updatesShutdownGrace))
			return exitLogic
		}
	}
}

func updatesRunOnceBody(ctx context.Context, logger *slog.Logger, f *schema.GenvFile, cfg *schema.UpdatesConfig, interval time.Duration, file, lockFile, hostFlag, targetFlag string) int {
	f, activeTarget, code := materializeSpecForCommand("updates", file, f, hostFlag, targetFlag)
	if code != exitOK {
		logger.Warn("updates.check.target", slog.Int("exit", code))
		return code
	}
	lockPath := lockPathForSpec(file, lockFile)
	unlock, err := genvfile.LockMutation(lockPath)
	if err != nil {
		logger.Warn("updates.check.lock", slog.Any("err", err))
		return exitIO
	}
	defer unlock()
	lf, err := genvfile.ReadLock(lockPath)
	if err != nil {
		logger.Warn("updates.check.lock", slog.Any("err", err))
		return exitIO
	}
	if schema.IsPortableVersion(f.SchemaVersion) {
		available := resolver.Detect()
		_, code := applyLockGate("updates", lockPath, lf, activeTarget, available, true, false, true, "")
		if code != exitOK {
			logger.Warn("updates.check.lock", slog.Int("exit", code), slog.String("reason", "foreign lock refused"))
			return code
		}
	}
	filters := updatesWorkerFilters(cfg)
	var prep helperPrep
	if cfg.AutoApply {
		// When the privileged helper is enabled, refresh what the plan below
		// cannot refresh itself, so it sees current versions.
		prep = refreshIndexesViaHelper(ctx, logger, f, lf, filters)
	}
	planStarted := time.Now()
	plan, err := updatesBuildPlan(upgrade.UpgradeOptions{
		Spec:       f,
		Lock:       lf,
		Filters:    filters,
		Context:    ctx,
		Stdin:      strings.NewReader(""),
		Unattended: true,
	})
	planDur := time.Since(planStarted).Round(time.Millisecond)
	if err != nil {
		logger.Warn("updates.check.plan", slog.Any("err", err), slog.Duration("duration", planDur))
		return exitUsage
	}
	for _, warn := range plan.Warnings {
		if isUpdatesConfigDriftWarning(warn) {
			logger.Warn("updates.check.warning", slog.String("kind", "config-drift"), slog.String("warning", warn))
			continue
		}
		logger.Info("updates.check.warning", slog.String("warning", warn))
	}
	if err := ctx.Err(); err != nil {
		logger.Warn("updates.check.timeout", slog.Any("err", err), slog.Duration("duration", planDur))
		return exitLogic
	}
	if !cfg.AutoApply {
		outdated := countPlannedPackages(plan)
		logger.Info("updates.check.planned", slog.Int("packages", outdated), slog.Int("batches", len(plan.Actions)), slog.Int("skipped", len(plan.Skipped)), slog.Bool("auto_apply", false), slog.Duration("duration", planDur))
		if outdated > 0 {
			notifyUpdates(ctx, cfg.Notify, "genv updates", fmt.Sprintf("%d package(s) have updates available", outdated), logger)
		}
		return exitOK
	}
	// Anything an interrupted run left unconfirmed is reported before new work
	// starts, and left in place: a human decides, not the timer.
	reportUncertainPendingActions(lockPath)

	// A package whose watching service cannot be restarted *and verified* without
	// a human is not upgraded at all. Upgrading it and skipping the restart would
	// leave a service running against a binary nobody has restarted, which is
	// exactly the failure this feature exists to prevent.
	deferred := withSamePackage(lf, backgroundUpgradeDeferrals(f.Services, plan))
	if len(deferred) > 0 {
		for _, id := range deferred {
			logger.Info("updates.apply.deferred",
				slog.String("id", id),
				slog.String("reason", "watched service needs an interactive restart or health check"),
			)
		}
		plan = filterUpgradePlanExcluding(plan, deferred)
	}

	// Snapshot the installed versions before RunUpgrade mutates the lock in
	// place. Reading them afterwards would compare each version against itself
	// and conclude nothing changed, so nothing would ever be restarted.
	preUpgradeVersions := lockInstalledVersions(lf)
	// Upgrades the helper finished after an earlier run stopped waiting.
	reconciled, settled := reconcileHelperRequests(ctx, logger, lf, lockPath, preUpgradeVersions)

	diagnostics := newUpdatesDiagnosticWriter(updatesDiagnosticLimit)
	runResult := updatesRunUpgrade(ctx, upgrade.UpgradeRunOptions{Plan: plan, Lock: lf, LockPath: lockPath, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: diagnostics, ExternalMode: externalpkg.ExecutionUnattended, Unattended: true, SourceRoot: sourceRootForSpec(file, f)})
	// Elevation-skipped pacman/apt/dnf packages may be delegated to the
	// privileged helper when it is installed and enabled. Root policy is
	// still the authority. A pacman request is a full upgrade, which root has
	// to allow with system.enabled.
	helperOut := applyHelperDelegations(ctx, logger, addSkips(runResult.Skipped, prep.extra, deferred), plan.Actions, lf, helperRun{lockPath: lockPath, prep: prep, resolved: settled})
	for id, from := range helperOut.From {
		// A reconciled package already has its older version here.
		if !slices.ContainsFunc(reconciled, func(lp genvfile.LockedPackage) bool { return lp.ID == id }) {
			preUpgradeVersions[id] = from
		}
	}
	runResult.Upgraded = mergeUpgraded(runResult.Upgraded, reconciled, helperOut.Upgraded)
	if len(reconciled) > 0 || helperOut.LockChanged {
		// LockMutation is held for this whole body; RunUpgrade already wrote
		// once, so persist helper version bumps under the same guard.
		if err := genvfile.WriteLock(lockPath, lf); err != nil {
			runResult.LockWriteError = err
		} else {
			// This wrote the complete lock, so an earlier failure is made up for.
			runResult.LockWriteError = nil
		}
	}
	runResult.Skipped = append(helperOut.Skipped, helperOut.Deferred...)
	runResult.Errors = append(runResult.Errors, helperOut.Errors...)
	matchedErrors := make([]bool, len(runResult.Errors))
	for _, failure := range runResult.Failures {
		sanitizedIDs := make([]string, len(failure.IDs))
		for i, id := range failure.IDs {
			sanitizedIDs[i] = sanitizeAndBoundUpdatesDiagnostic(id, updatesDiagnosticLimit)
		}
		logger.Warn("updates.apply.failed", slog.Any("ids", sanitizedIDs), slog.String("err", sanitizeAndBoundUpdatesDiagnostic(failure.Err.Error(), updatesDiagnosticLimit)))
		for i, runErr := range runResult.Errors {
			if !matchedErrors[i] && errors.Is(runErr, failure.Err) {
				matchedErrors[i] = true
				break
			}
		}
	}
	for i, runErr := range runResult.Errors {
		if !matchedErrors[i] {
			logger.Warn("updates.apply.failed", slog.Any("ids", []string(nil)), slog.String("err", sanitizeAndBoundUpdatesDiagnostic(runErr.Error(), updatesDiagnosticLimit)))
		}
	}
	if rendered := strings.TrimSpace(sanitizeAndBoundUpdatesDiagnostic(diagnostics.String(), updatesDiagnosticLimit)); rendered != "" {
		logger.Warn("updates.apply.diagnostics", slog.String("diagnostics", rendered))
	}
	for _, skipped := range runResult.Skipped {
		logger.Info("updates.apply.skipped", slog.String("id", skipped.ID), slog.String("manager", skipped.Manager), slog.String("reason", skipped.Reason))
	}
	// Follow an unattended upgrade through to the services that watch what it
	// changed. Without this the timer replaced binaries under running services
	// and never restarted them, which is the exact failure this feature exists
	// to prevent — and it was silent, because nothing claimed otherwise.
	//
	// Background mode drops any service whose readiness cannot be judged without
	// a human; those packages were already deferred above, so the two decisions
	// agree. A failure here is logged and left in the lock rather than retried:
	// replaying a restart unattended would be acting on a guess.
	//
	// Another package's failure does not hold this back: Upgraded holds only
	// packages that did change, and no later run would see them as outdated.
	//
	// Out of time, it may use half of what is left before the supervisor's limit.
	finishCtx, finishCancel := ctx, context.CancelFunc(func() {})
	if d, ok := ctx.Deadline(); ok {
		finishCtx, finishCancel = context.WithDeadline(context.WithoutCancel(ctx), d.Add(updatesShutdownReserve(interval)/2))
	}
	defer finishCancel()
	if len(runResult.Upgraded) > 0 {
		sourceRoot := sourceRootForSpec(file, f)
		outcomes := runRestartPhase(finishCtx, restartPhaseRequest{
			Services:        f.Services,
			Evidence:        upgradeEvidenceFromLock(preUpgradeVersions, lockPath, runResult.Upgraded),
			LockPath:        lockPath,
			SourceRoot:      sourceRoot,
			Background:      true,
			Deps:            defaultRestartDeps(sourceRoot, f.Services),
			LockAlreadyHeld: true, // this run holds the lock mutex from LockMutation
		})
		for _, o := range outcomes {
			switch {
			case o.PendingError != nil:
				logger.Warn("updates.apply.pending", slog.String("service", o.Service), slog.Any("err", o.PendingError))
			case o.Err != nil:
				logger.Warn("updates.apply.restart", slog.String("service", o.Service), slog.Any("err", o.Err))
			case o.ReadinessError != nil:
				logger.Warn("updates.apply.readiness", slog.String("service", o.Service), slog.Any("err", o.ReadinessError))
			case o.Action == service.ActionSkip, o.Action == service.ActionDefer:
				logger.Info("updates.apply.deferred", slog.String("service", o.Service), slog.String("reason", o.Reason))
			default:
				logger.Info("updates.apply.restarted", slog.String("service", o.Service), slog.String("action", pastTenseRestartAction(o.Action)))
			}
		}
	}

	// The lock is saved and the restarts were attempted, so finished helper
	// requests need no follow-up. Otherwise the next run repeats this step.
	if runResult.LockWriteError == nil && finishCtx.Err() == nil {
		settleHelperRequests(logger, lockPath, append(settled, helperOut.settled...), helperOut.unanswered)
	}

	logger.Info("updates.apply.completed", slog.Int("upgraded", len(runResult.Upgraded)), slog.Int("skipped", len(runResult.Skipped)), slog.Int("errors", len(runResult.Errors)), slog.Bool("auto_apply", true))
	notifyUpdates(ctx, cfg.Notify, "genv updates", fmt.Sprintf("auto-apply completed: %d upgraded, %d error(s)", len(runResult.Upgraded), len(runResult.Errors)), logger)
	if runResult.LockWriteError != nil {
		logger.Warn("updates.apply.lock", slog.Any("err", runResult.LockWriteError))
		return exitIO
	}
	if len(runResult.Errors) > 0 {
		return exitLogic
	}
	return exitOK
}

func updatesLogger() (*slog.Logger, func(), error) {
	path, err := updatesLogPath()
	if err != nil {
		return nil, nil, err
	}
	if err := rotateUpdatesLog(path); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("opening updates log: %w", err)
	}
	return slog.New(slog.NewTextHandler(f, nil)), func() { _ = f.Close() }, nil
}

func updatesLogPath() (string, error) {
	dir, err := genvfile.DefaultDir()
	if err != nil {
		return "", fmt.Errorf("locating updates log directory: %w", err)
	}
	return filepath.Join(dir, "updates.log"), nil
}

func updatesLogPathOrFallback() string {
	path, err := updatesLogPath()
	if err != nil {
		return "updates.log"
	}
	return path
}

func rotateUpdatesLog(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating updates log directory: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat updates log: %w", err)
	}
	if info.Size() <= 1<<20 {
		return nil
	}
	if err := os.Rename(path, path+".1"); err != nil {
		return fmt.Errorf("rotate updates log: %w", err)
	}
	return nil
}

// updatesWorkerFilters is the filter set the scheduled worker passes to the
// planner. Preflight uses the same mapping and does not accept filter flags.
func updatesWorkerFilters(cfg *schema.UpdatesConfig) output.UpgradeFilters {
	filters := output.UpgradeFilters{HooksSkipped: true}
	if cfg == nil {
		return filters
	}
	filters.Only = cfg.Only
	filters.Skip = cfg.Skip
	filters.OnlyManager = cfg.OnlyManagers
	filters.SkipManager = cfg.SkipManagers
	return filters
}

func isUpdatesConfigDriftWarning(warn string) bool {
	return strings.Contains(warn, "config-drift") || strings.Contains(warn, "matched no tracked packages")
}

// countPlannedPackages returns the total number of packages across all planned
// upgrade actions. A batched action (e.g. one `brew upgrade a b c`) holds many
// packages, so counting actions would undercount; the notification reports
// packages, not batches.
func countPlannedPackages(plan upgrade.UpgradePlan) int {
	n := 0
	for _, action := range plan.Actions {
		n += len(action.LPs)
	}
	return n
}

func notifyUpdates(_ context.Context, enabled bool, title, message string, logger *slog.Logger) {
	if !enabled {
		return
	}
	var notifier string
	var args []string
	switch {
	case service.IsLaunchdAvailable():
		notifier = "osascript"
		args = []string{"-e", fmt.Sprintf("display notification %q with title %q", message, title)}
	default:
		notifier = "notify-send"
		args = []string{title, message}
	}
	path, err := updatesLookPath(notifier)
	if err != nil {
		logger.Warn("updates.notify.unavailable", slog.String("notifier", notifier), slog.Any("err", err))
		return
	}
	// Never block the scheduled worker on a desktop notification. Under launchd,
	// osascript has been observed to ignore CommandContext cancel and hold the
	// process until the job deadline (exit 4) even after a successful plan.
	// The goroutine is tracked in updatesNotifyWG so the worker's exit path
	// can give it a bounded chance to finish logging before closeLog().
	updatesNotifyWG.Add(1)
	go func() {
		defer updatesNotifyWG.Done()
		runNotificationAsync(logger, notifier, path, args...)
	}()
}

// updatesNotifyWG tracks in-flight notification goroutines. Waited on with a
// bounded grace at worker exit so they never write to a closed log file.
var updatesNotifyWG sync.WaitGroup

func runNotificationAsync(logger *slog.Logger, notifier, path string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, path, args...).Run(); err != nil {
		logger.Warn("updates.notify.failed", slog.String("notifier", notifier), slog.Any("err", err))
	}
}
