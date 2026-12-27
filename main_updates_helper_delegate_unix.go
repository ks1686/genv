//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ks1686/genv/internal/adapter"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/helperclient"
	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/helperserve"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
	"github.com/ks1686/genv/internal/upgrade"
)

// helperSocketPath resolves the installed helper socket. Tests replace it.
var helperSocketPath = defaultHelperSocketPath

func defaultHelperSocketPath() (string, error) {
	l, err := helperinstall.LayoutFor(runtime.GOOS)
	if err != nil {
		return "", err
	}
	return l.Path(l.RuntimeDir, l.SocketName), nil
}

// helperCall dials the helper. Tests replace it.
var helperCall = defaultHelperCall

func defaultHelperCall(ctx context.Context, socket string, req helperserve.Request) (helperserve.Response, error) {
	return helperclient.Client{Socket: socket}.Call(ctx, req)
}

func helperManagerOK(manager string) bool {
	switch manager {
	case "pacman", "apt", "dnf":
		return true
	default:
		return false
	}
}

func elevationSkipReason(reason string) bool {
	return strings.HasPrefix(reason, resolver.UnattendedElevationReason)
}

type helperDelegateResult struct {
	Upgraded []genvfile.LockedPackage
	Deferred []resolver.SkippedPackage
	Skipped  []resolver.SkippedPackage
	Errors   []error
	// From is the installed version before each upgrade in Upgraded.
	From map[string]string
	// LockChanged is set when the in-memory lock differs from the one on disk.
	LockChanged bool
	// settled requests need no follow-up once the lock is saved and services
	// are restarted. unanswered ones may still be running.
	settled    []helperPending
	unanswered []helperPending
}

// helperPrep is what the worker learned before planning.
type helperPrep struct {
	// extra lists outdated packages the plan cannot see.
	extra []resolver.SkippedPackage
	// pacmanChecked is set once the full upgrade was compared with the spec.
	// pacmanHold then says why it must not run, or is empty.
	pacmanChecked bool
	pacmanHold    string
}

// helperRun is the context of one delegation.
type helperRun struct {
	lockPath string
	prep     helperPrep
	// resolved requests were settled earlier in this run.
	resolved []helperPending
}

type helperBatch struct {
	manager string
	pkgs    []string
	lps     []genvfile.LockedPackage
	skips   []resolver.SkippedPackage
}

// helperAllowlist asks the helper which managers and packages root allows.
// It only keeps requests narrow; the helper checks every request itself.
func helperAllowlist(ctx context.Context, socket string) (helperpolicy.Summary, error) {
	resp, err := helperCall(ctx, socket, helperserve.Request{Op: helperserve.OpStatus})
	if err != nil {
		return helperpolicy.Summary{}, err
	}
	if !resp.OK {
		return helperpolicy.Summary{}, fmt.Errorf("helper %s: %s", resp.Result, resp.Reason)
	}
	var sum helperpolicy.Summary
	if err := json.Unmarshal(resp.Detail, &sum); err != nil {
		return helperpolicy.Summary{}, fmt.Errorf("helper status: %w", err)
	}
	return sum, nil
}

func helperAllows(allow helperpolicy.Summary, manager, pkg string) bool {
	t := allow.Tracked
	return t.Enabled && slices.Contains(t.Managers, manager) && slices.Contains(t.Packages, pkg) &&
		(manager != "pacman" || allow.System.Enabled)
}

// helperUserOutput runs a read-only query as the calling user. Tests replace it.
// helperPacmanOutdated lists outdated packages without touching the system
// database. Refreshing that one alone would set up a partial upgrade.
var helperPacmanOutdated = adapter.Checkupdates

var helperUserOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// addSkips appends extra skips for packages the plan did not already skip.
func addSkips(skipped, extra []resolver.SkippedPackage, excluded []string) []resolver.SkippedPackage {
	for _, sk := range extra {
		if !slices.Contains(excluded, sk.ID) && !slices.ContainsFunc(skipped, func(s resolver.SkippedPackage) bool { return s.ID == sk.ID }) {
			skipped = append(skipped, sk)
		}
	}
	return skipped
}

func logHelperUnreachable(logger *slog.Logger, op string, err error) {
	if logger != nil {
		logger.Info("updates.apply.helper",
			slog.String("op", op),
			slog.String("result", "unreachable"),
			slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(err.Error(), updatesDiagnosticLimit)),
		)
	}
}

// refreshIndexesViaHelper brings package metadata up to date before planning, as
// far as that is possible without elevation, and returns outdated packages the
// plan cannot see. Only managers with a tracked, allowlisted package are used.
//   - apt: the helper runs apt-get update.
//   - dnf: the calling user has its own cache, so it is refreshed as that user.
//   - pacman: checkupdates reads a private copy of the database.
func refreshIndexesViaHelper(ctx context.Context, logger *slog.Logger, spec *schema.GenvFile, lf *genvfile.LockFile, filters output.UpgradeFilters) (prep helperPrep) {
	socket, err := helperSocketPath()
	if err != nil || socket == "" {
		return prep
	}
	if _, err := os.Stat(socket); err != nil {
		return prep
	}
	kept, _, _, err := upgrade.ApplyFilters(spec, lf, filters)
	if err != nil || !slices.ContainsFunc(kept, func(lp genvfile.LockedPackage) bool { return helperManagerOK(lp.Manager) }) {
		return prep
	}
	refreshes := !resolver.PrivilegeProbe() // else the planner refreshes apt and dnf itself
	allow, err := helperAllowlist(ctx, socket)
	if err != nil {
		logHelperUnreachable(logger, helperserve.OpStatus, err)
		return prep
	}
	byManager := map[string][]genvfile.LockedPackage{}
	for _, lp := range kept {
		if helperManagerOK(lp.Manager) && helperAllows(allow, lp.Manager, lp.PkgName) {
			byManager[lp.Manager] = append(byManager[lp.Manager], lp)
		}
	}
	report := func(manager, result, reason string) {
		if logger != nil {
			logger.Info("updates.check.helper_refresh",
				slog.String("manager", manager),
				slog.String("result", result),
				slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(reason, updatesDiagnosticLimit)),
			)
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, resolver.DefaultIndexRefreshTimeout)
	defer cancel()
	if refreshes && len(byManager["apt"]) > 0 {
		resp, err := helperCall(callCtx, socket, helperserve.Request{Op: helperserve.OpRefreshIndex, Manager: "apt"})
		if err != nil {
			logHelperUnreachable(logger, helperserve.OpRefreshIndex, err)
		} else {
			report("apt", resp.Result, resp.Reason)
		}
	}
	if refreshes && len(byManager["dnf"]) > 0 {
		if _, err := helperUserOutput(callCtx, "dnf", "-q", "makecache", "--refresh"); err != nil {
			report("dnf", helperserve.ResultFailed, err.Error())
		} else {
			report("dnf", helperserve.ResultApplied, "")
		}
	}
	if len(byManager["pacman"]) > 0 {
		prep.pacmanChecked, prep.pacmanHold = true, pacmanHold(spec, lf, filters)
		outdated, err := helperPacmanOutdated(callCtx)
		if err != nil {
			report("pacman", helperserve.ResultFailed, "checkupdates (pacman-contrib): "+err.Error())
		}
		for _, lp := range byManager["pacman"] {
			if _, ok := outdated[lp.PkgName]; ok {
				prep.extra = append(prep.extra, resolver.SkippedPackage{ID: lp.ID, Manager: lp.Manager, Reason: resolver.UnattendedElevationReason})
			}
		}
	}
	return prep
}

// ambiguousID reports whether the lock lists an id twice, for example after its
// package was changed by hand. Filters, versions and restarts go by id, so they
// could then be about the other package.
func ambiguousID(lf *genvfile.LockFile, id string) bool {
	n := 0
	for _, lp := range lf.Packages {
		if lp.ID == id {
			n++
		}
	}
	return n > 1
}

// inPacmanDB reports whether a tracked package is changed by pacman -Syu.
func inPacmanDB(manager string) bool {
	return manager == "pacman" || manager == "paru" || manager == "yay"
}

// pacmanHold compares a full upgrade with what the spec allows an unattended run
// to change. One tracked package that must stay as it is holds all of it back,
// outdated or not: pacman refreshes its database once more when it runs, so no
// earlier look at the updates can tell what it will change.
func pacmanHold(spec *schema.GenvFile, lf *genvfile.LockFile, filters output.UpgradeFilters) string {
	pkgs := map[string]schema.Package{}
	for _, p := range spec.Packages {
		pkgs[p.ID] = p
	}
	allowed, _, _, err := upgrade.ApplyFilters(spec, lf, filters)
	if err != nil {
		return "the updates filters cannot be checked"
	}
	var all []genvfile.LockedPackage
	for _, lp := range lf.Packages {
		if inPacmanDB(lp.Manager) && ambiguousID(lf, lp.ID) {
			return lp.ID + " is in the lock file more than once"
		}
		if !inPacmanDB(lp.Manager) {
			continue
		}
		if !slices.ContainsFunc(allowed, func(o genvfile.LockedPackage) bool { return o.ID == lp.ID }) {
			return lp.ID + " is excluded from unattended updates"
		}
		if upgrade.VersionPinned(lp, pkgs[lp.ID]) {
			return lp.ID + " has a version constraint"
		}
		all = append(all, lp)
	}
	if held := backgroundUpgradeDeferrals(spec.Services, upgrade.UpgradePlan{Actions: []resolver.UpgradeAction{{LPs: all}}}); len(held) > 0 {
		return held[0] + " is watched by a service that needs an interactive restart or health check"
	}
	return ""
}

// applyHelperDelegations tries the privileged helper for elevation-skipped
// pacman/apt/dnf packages. Policy on the helper remains authority. Missing
// socket or dial failure leaves the original elevation skips unchanged.
// Never calls apply-system.
func applyHelperDelegations(ctx context.Context, logger *slog.Logger, skipped []resolver.SkippedPackage, actions []resolver.UpgradeAction, lf *genvfile.LockFile, run helperRun) helperDelegateResult {
	out := helperDelegateResult{From: map[string]string{}}
	if len(skipped) == 0 {
		return out
	}

	byID := lockedFromActions(actions)
	if lf != nil {
		for _, lp := range lf.Packages {
			if _, ok := byID[lp.ID]; !ok {
				byID[lp.ID] = lp
			}
		}
	}

	batches := map[string]*helperBatch{}
	var order []string
	var leftover []resolver.SkippedPackage

	for _, sk := range skipped {
		if !elevationSkipReason(sk.Reason) || !helperManagerOK(sk.Manager) {
			leftover = append(leftover, sk)
			continue
		}
		lp, ok := byID[sk.ID]
		if !ok || lp.PkgName == "" {
			leftover = append(leftover, sk)
			continue
		}
		if lf != nil && ambiguousID(lf, sk.ID) {
			sk.Reason = "helper: this id is in the lock file more than once"
			leftover = append(leftover, sk)
			continue
		}
		b, ok := batches[sk.Manager]
		if !ok {
			b = &helperBatch{manager: sk.Manager}
			batches[sk.Manager] = b
			order = append(order, sk.Manager)
		}
		b.pkgs = append(b.pkgs, lp.PkgName)
		b.lps = append(b.lps, lp)
		b.skips = append(b.skips, sk)
	}
	if len(order) == 0 {
		out.Skipped = leftover
		return out
	}

	socket, err := helperSocketPath()
	if err != nil || socket == "" {
		out.Skipped = append(leftover, flattenBatchSkips(batches, order)...)
		return out
	}
	if _, err := os.Stat(socket); err != nil {
		// Helper not installed/enabled — same as today.
		out.Skipped = append(leftover, flattenBatchSkips(batches, order)...)
		return out
	}

	allow, err := helperAllowlist(ctx, socket)
	if err != nil {
		logHelperUnreachable(logger, helperserve.OpStatus, err)
		out.Skipped = append(leftover, flattenBatchSkips(batches, order)...)
		return out
	}

	// Version checks and requests share one time limit, which leaves room to
	// save the lock and restart services.
	callCtx, cancel := helperCallContext(ctx)
	defer cancel()
	for _, mgr := range order {
		// One package outside the policy must not block the allowed ones.
		b, refused := batches[mgr].split(allow)
		out.Skipped = append(out.Skipped, refused...)
		if len(b.pkgs) == 0 {
			continue
		}
		if b.manager == "pacman" {
			why := run.prep.pacmanHold
			if !run.prep.pacmanChecked {
				why = "the full upgrade could not be checked"
			}
			if why != "" {
				for _, sk := range b.skips {
					sk.Reason = "helper: full pacman upgrade held back: " + why
					out.Deferred = append(out.Deferred, sk)
				}
				continue
			}
		}
		watch, before, unread := b.watch(callCtx, lf)
		if b.manager == "pacman" && unread != "" {
			for _, sk := range b.skips {
				sk.Reason = "helper: full pacman upgrade held back: the installed version of " + unread + " could not be read"
				out.Deferred = append(out.Deferred, sk)
			}
			continue
		}
		out.Skipped = append(out.Skipped, b.dropUnreadable(before)...)
		if len(b.pkgs) == 0 {
			continue
		}
		// Record the request first. This process can be stopped at any point
		// after sending it, while the helper carries on.
		prior, err := rememberHelperRequests(run.lockPath, before, run.resolved)
		if err != nil {
			for _, sk := range b.skips {
				sk.Reason = "helper: could not record the request"
				out.Skipped = append(out.Skipped, sk)
			}
			out.Errors = append(out.Errors, fmt.Errorf("helper %s: record request: %w", b.manager, err))
			continue
		}
		// An answer means the helper finished every earlier request, so the
		// version from before an unanswered one is the baseline now.
		for i := range before {
			if p, ok := prior[before[i].ID]; ok {
				before[i].From = p.From
			}
		}
		// A refused request says nothing about an earlier one.
		keepEarlier := func() {
			for _, e := range before {
				if p, ok := prior[e.ID]; ok {
					out.unanswered = append(out.unanswered, p)
				} else {
					out.settled = append(out.settled, e)
				}
			}
		}
		resp, err := helperCall(callCtx, socket, helperserve.Request{
			Op:       b.op(),
			Manager:  b.manager,
			Packages: b.uniquePkgs(),
		})
		if errors.Is(err, helperclient.ErrNotSent) {
			logHelperUnreachable(logger, b.op(), err)
			keepEarlier()
			out.Skipped = append(out.Skipped, b.skips...)
			continue
		}
		if err != nil {
			// The helper may still finish this. The next run checks.
			logHelperUnreachable(logger, b.op(), err)
			out.unanswered = append(out.unanswered, before...)
			out.Skipped = append(out.Skipped, b.skips...)
			continue
		}
		reason := sanitizeAndBoundUpdatesDiagnostic(resp.Reason, updatesDiagnosticLimit)
		switch resp.Result {
		case helperserve.ResultApplied, helperserve.ResultFailed:
			unchanged := "helper: already up to date"
			if resp.Result == helperserve.ResultFailed {
				unchanged = "helper failed: " + reason
				out.Errors = append(out.Errors, errHelperFailed(b.manager, reason))
			} else if reason != "" && logger != nil {
				logger.Warn("updates.apply.helper", slog.String("manager", b.manager), slog.String("reason", reason))
			}
			skip := func(id, why string) {
				for _, sk := range b.skips {
					if sk.ID == id {
						sk.Reason = why
						out.Skipped = append(out.Skipped, sk)
					}
				}
			}
			// Only a changed version is an upgrade. After a failure, some or
			// all packages may have changed.
			for i, lp := range watch {
				v := installedVersion(callCtx, lp)
				if v == "" {
					out.unanswered = append(out.unanswered, before[i])
					skip(lp.ID, "helper: could not confirm the installed version")
					continue
				}
				out.settled = append(out.settled, before[i])
				if v != lp.InstalledVersion {
					lp.InstalledVersion = v
					setLockVersion(lf, lp)
					out.LockChanged = true
				}
				if v == before[i].From {
					skip(lp.ID, unchanged)
					continue
				}
				out.Upgraded = append(out.Upgraded, lp)
				out.From[lp.ID] = before[i].From
				if logger != nil {
					logger.Info("updates.apply.helper",
						slog.String("id", lp.ID),
						slog.String("manager", lp.Manager),
						slog.String("result", helperserve.ResultApplied),
					)
				}
			}
		case helperserve.ResultDeferred:
			keepEarlier()
			for _, sk := range b.skips {
				sk.Reason = "helper deferred: " + resp.Reason
				out.Deferred = append(out.Deferred, sk)
			}
			if logger != nil {
				logger.Info("updates.apply.deferred", slog.String("manager", b.manager), slog.String("reason", reason))
			}
		case helperserve.ResultDenied:
			keepEarlier()
			for _, sk := range b.skips {
				sk.Reason = "helper denied: " + resp.Reason
				if resp.Reason == "unknown op" {
					sk.Reason = "helper denied: the installed helper is older than this genv; reinstall it"
				}
				out.Skipped = append(out.Skipped, sk)
			}
		default:
			out.unanswered = append(out.unanswered, before...)
			for _, sk := range b.skips {
				sk.Reason = "helper: unexpected result " + resp.Result
				out.Skipped = append(out.Skipped, sk)
			}
		}
	}

	// Only the in-memory lock was changed. The caller (updatesRunOnceBody)
	// holds genvfile.LockMutation and is responsible for WriteLock.
	out.Skipped = append(out.Skipped, leftover...)
	return out
}

// helperCallContext keeps part of the run's time back, so a slow helper does not
// use up what is needed to save the lock and restart services.
func helperCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if d, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, d.Add(-min(time.Minute, time.Until(d)/3)))
	}
	return context.WithCancel(ctx)
}

func (b *helperBatch) op() string {
	if b.manager == "pacman" {
		return helperserve.OpApplyPacman
	}
	return helperserve.OpApplyTracked
}

// uniquePkgs drops repeats: two tracked IDs can name the same package.
func (b *helperBatch) uniquePkgs() []string {
	var out []string
	for _, p := range b.pkgs {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// watch lists the tracked packages a request can change, with the versions
// installed now. A pacman request is a full upgrade, so that is every tracked
// package in the pacman database. A package whose version cannot be read is left
// out, because no change could be confirmed; unread names one of them.
func (b *helperBatch) watch(ctx context.Context, lf *genvfile.LockFile) (watch []genvfile.LockedPackage, before []helperPending, unread string) {
	all := slices.Clone(b.lps)
	if b.manager == "pacman" && lf != nil {
		for _, lp := range lf.Packages {
			if inPacmanDB(lp.Manager) && !slices.ContainsFunc(all, func(o genvfile.LockedPackage) bool { return o.ID == lp.ID }) {
				all = append(all, lp)
			}
		}
	}
	for _, lp := range all {
		v := installedVersion(ctx, lp)
		if v == "" {
			unread = lp.ID
			continue
		}
		watch = append(watch, lp)
		before = append(before, helperPending{ID: lp.ID, Manager: lp.Manager, PkgName: lp.PkgName, From: v, SentAt: time.Now().UTC()})
	}
	return watch, before, unread
}

// helperQueryLimit is how long one version query is waited for.
const helperQueryLimit = 10 * time.Second

// installedVersion returns "" when the version cannot be read or time is up. The
// query cannot be cancelled, so one that hangs is left to its own time limit.
func installedVersion(ctx context.Context, lp genvfile.LockedPackage) string {
	if ctx.Err() != nil {
		return ""
	}
	// One slow package must not use up the time of the others.
	ctx, cancel := context.WithTimeout(ctx, helperQueryLimit)
	defer cancel()
	query, answer := helperQueryVersion, make(chan string, 1)
	go func() {
		v, err := query(lp.Manager, lp.PkgName)
		if err != nil {
			v = ""
		}
		answer <- v
	}()
	select {
	case v := <-answer:
		return v
	case <-ctx.Done():
		return ""
	}
}

// installedVersions asks for all versions at once, so a slow package cannot keep
// the others from being followed up.
func installedVersions(ctx context.Context, pending []helperPending) []string {
	out := make([]string, len(pending))
	var wg sync.WaitGroup
	for i, p := range pending {
		wg.Go(func() {
			out[i] = installedVersion(ctx, genvfile.LockedPackage{ID: p.ID, Manager: p.Manager, PkgName: p.PkgName})
		})
	}
	wg.Wait()
	return out
}

// dropUnreadable removes packages without a known version from the request.
func (b *helperBatch) dropUnreadable(known []helperPending) []resolver.SkippedPackage {
	kept := helperBatch{manager: b.manager}
	var dropped []resolver.SkippedPackage
	for i, lp := range b.lps {
		if !slices.ContainsFunc(known, func(p helperPending) bool { return p.ID == lp.ID }) {
			sk := b.skips[i]
			sk.Reason = "helper: could not read the installed version"
			dropped = append(dropped, sk)
			continue
		}
		kept.pkgs = append(kept.pkgs, b.pkgs[i])
		kept.lps = append(kept.lps, lp)
		kept.skips = append(kept.skips, b.skips[i])
	}
	*b = kept
	return dropped
}

func setLockVersion(lf *genvfile.LockFile, lp genvfile.LockedPackage) {
	if lf == nil {
		return
	}
	for i := range lf.Packages {
		if lf.Packages[i].ID == lp.ID {
			lf.Packages[i].InstalledVersion = lp.InstalledVersion
		}
	}
}

// split separates the packages root allows from the ones it does not.
func (b *helperBatch) split(allow helperpolicy.Summary) (*helperBatch, []resolver.SkippedPackage) {
	kept := &helperBatch{manager: b.manager}
	var refused []resolver.SkippedPackage
	for i, pkg := range b.pkgs {
		if !helperAllows(allow, b.manager, pkg) {
			sk := b.skips[i]
			sk.Reason = "helper denied: not in the root policy"
			if b.manager == "pacman" && !allow.System.Enabled {
				sk.Reason = "helper denied: pacman needs system.enabled in the root policy (Arch does not support partial upgrades)"
			}
			refused = append(refused, sk)
			continue
		}
		kept.pkgs = append(kept.pkgs, pkg)
		kept.lps = append(kept.lps, b.lps[i])
		kept.skips = append(kept.skips, b.skips[i])
	}
	return kept, refused
}

func flattenBatchSkips(batches map[string]*helperBatch, order []string) []resolver.SkippedPackage {
	var out []resolver.SkippedPackage
	for _, mgr := range order {
		out = append(out, batches[mgr].skips...)
	}
	return out
}

func lockedFromActions(actions []resolver.UpgradeAction) map[string]genvfile.LockedPackage {
	out := make(map[string]genvfile.LockedPackage)
	for _, a := range actions {
		for _, lp := range a.LPs {
			out[lp.ID] = lp
		}
	}
	return out
}

// helperQueryVersion reads an installed version. Tests replace it.
var helperQueryVersion = func(manager, pkg string) (string, error) {
	if inPacmanDB(manager) {
		manager = "pacman" // one database; paru or yay may be missing
	}
	mgr := adapter.ByName(manager)
	if mgr == nil {
		return "", fmt.Errorf("unknown manager %q", manager)
	}
	return mgr.QueryVersion(pkg)
}

const (
	// helperPendingMaxAge is how long an unchanged package is followed up. The
	// helper has long finished or failed by then. The installed version is
	// always checked before an entry is dropped, however old it is.
	helperPendingMaxAge = 24 * time.Hour
	// helperPendingAbandoned drops entries whose version stays unreadable.
	helperPendingAbandoned = 30 * 24 * time.Hour
)

// helperPending is one package from a request whose outcome is not settled:
// not answered yet, or answered but not yet saved and followed by restarts.
type helperPending struct {
	ID      string    `json:"id"`
	Manager string    `json:"manager"`
	PkgName string    `json:"pkgName"`
	From    string    `json:"from"` // installed version before the request
	SentAt  time.Time `json:"sentAt"`
}

// helperPendingPath names the journal of one lock file. The caller holds that
// lock's mutation guard, so no other run writes the same journal.
func helperPendingPath(lockPath string) (string, error) {
	dir, err := genvfile.DefaultDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(lockPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(dir, "updates-helper-pending-"+hex.EncodeToString(sum[:6])+".json"), nil
}

// helperJournal is the file behind helperPendingPath. genv v4.8.1 wrote only the
// list of requests.
type helperJournal struct {
	// Imported is set once this lock's entries were taken from the v4.8.0
	// journal, in the same write that saves them.
	Imported bool            `json:"v480Imported,omitempty"`
	Requests []helperPending `json:"requests"`
}

// readHelperJournal returns an error rather than an empty journal when the file
// exists but cannot be used. A damaged one is moved aside, so the next run works.
func readHelperJournal(lockPath string) (j helperJournal, err error) {
	if lockPath == "" {
		return j, nil
	}
	path, err := helperPendingPath(lockPath)
	if err != nil {
		return j, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		err = json.Unmarshal(data, &j.Requests)
	} else {
		err = json.Unmarshal(data, &j)
	}
	if err != nil {
		return helperJournal{}, errors.Join(fmt.Errorf("%s: %w", path, err), os.Rename(path, path+".damaged"))
	}
	return j, nil
}

func readHelperPending(lockPath string) ([]helperPending, error) {
	j, err := readHelperJournal(lockPath)
	return j.Requests, err
}

func writeHelperJournal(lockPath string, j helperJournal) error {
	if lockPath == "" {
		return nil
	}
	path, err := helperPendingPath(lockPath)
	if err != nil {
		return err
	}
	if len(j.Requests) == 0 && (!j.Imported || !legacyJournalExists()) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	// genv v4.8.1 reads only a list, so the flag is written only while needed.
	var content any = j.Requests
	if j.Imported && legacyJournalExists() {
		content = j
	}
	data, err := json.Marshal(content)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeHelperPending(lockPath string, pending []helperPending) error {
	j, err := readHelperJournal(lockPath)
	if err != nil {
		return err
	}
	j.Requests = pending
	return writeHelperJournal(lockPath, j)
}

// legacyJournalPath is the journal genv v4.8.0 shared between all lock files.
func legacyJournalPath() (string, error) {
	dir, err := genvfile.DefaultDir()
	return filepath.Join(dir, "updates-helper-pending.json"), err
}

func legacyJournalExists() bool {
	path, err := legacyJournalPath()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return !os.IsNotExist(err)
}

// importLegacyPending adds this lock's entries from the v4.8.0 journal to its
// own, once. The old entries had no From version, so the one in the lock stands
// in. That works only before the lock changes. The old file is left alone unless
// nothing else is in it, so a file that cannot be changed does no harm. One that
// cannot be read is given up at once: read later, it could repeat a restart.
func importLegacyPending(logger *slog.Logger, lf *genvfile.LockFile, lockPath string, j helperJournal) (helperJournal, error) {
	if j.Imported || lockPath == "" || !legacyJournalExists() {
		return j, nil
	}
	path, err := legacyJournalPath()
	if err != nil {
		return j, err
	}
	var old []struct {
		Lock string `json:"lock"`
		helperPending
	}
	data, unusable := os.ReadFile(path)
	if unusable == nil {
		unusable = json.Unmarshal(data, &old)
	}
	if unusable != nil {
		old = nil
		if logger != nil {
			logger.Warn("updates.apply.helper_pending", slog.Any("err", unusable),
				slog.String("reason", "requests left by genv v4.8.0 cannot be read; restart the services that use packages it upgraded"))
		}
	}
	merged := helperJournal{Imported: true, Requests: slices.Clone(j.Requests)}
	others := unusable != nil
	for _, e := range old {
		if e.Lock != lockPath {
			others = true
			continue
		}
		if pendingIndex(merged.Requests, e.ID) >= 0 {
			continue
		}
		i := slices.IndexFunc(lf.Packages, func(lp genvfile.LockedPackage) bool {
			return lp.ID == e.ID && lp.Manager == e.Manager && lp.PkgName == e.PkgName
		})
		if i < 0 {
			continue // no longer tracked
		}
		if lf.Packages[i].InstalledVersion == "" {
			if logger != nil {
				logger.Warn("updates.apply.helper_pending", slog.String("id", e.ID), slog.String("manager", e.Manager),
					slog.String("reason", "genv v4.8.0 left a request without a known earlier version; restart the services that use this package if it was upgraded"))
			}
			continue
		}
		e.From = lf.Packages[i].InstalledVersion
		merged.Requests = append(merged.Requests, e.helperPending)
	}
	if err := writeHelperJournal(lockPath, merged); err != nil {
		return j, err
	}
	if !others {
		_ = os.Remove(path)
	}
	return merged, nil
}

func pendingIndex(list []helperPending, id string) int {
	return slices.IndexFunc(list, func(p helperPending) bool { return p.ID == id })
}

// rememberHelperRequests adds entries to the journal and returns the earlier
// entries that are still open. Those keep their From version in the journal,
// because a restart may still be owed for it.
func rememberHelperRequests(lockPath string, entries, resolved []helperPending) (map[string]helperPending, error) {
	pending, err := readHelperPending(lockPath)
	if err != nil {
		return nil, err
	}
	prior := map[string]helperPending{}
	for _, e := range entries {
		i := pendingIndex(pending, e.ID)
		if i < 0 {
			pending = append(pending, e)
			continue
		}
		if pendingIndex(resolved, e.ID) < 0 {
			prior[e.ID] = pending[i]
		}
		e.From = pending[i].From
		pending[i] = e
	}
	return prior, writeHelperPending(lockPath, pending)
}

// settleHelperRequests drops finished entries and keeps the unanswered ones.
// Call it only after the lock is saved and the restart phase ran: until then the
// entries are the only record. If it is not reached, the next run repeats the
// restarts, which is the safe side.
func settleHelperRequests(logger *slog.Logger, lockPath string, settled, unanswered []helperPending) {
	if len(settled) == 0 && len(unanswered) == 0 {
		return
	}
	pending, err := readHelperPending(lockPath)
	if err == nil {
		pending = slices.DeleteFunc(pending, func(p helperPending) bool {
			return pendingIndex(settled, p.ID) >= 0 || pendingIndex(unanswered, p.ID) >= 0
		})
		err = writeHelperPending(lockPath, append(pending, unanswered...))
	}
	if err != nil && logger != nil {
		logger.Warn("updates.apply.helper_pending", slog.Any("err", err))
	}
}

// reconcileHelperRequests finds packages an earlier request did upgrade after
// the worker stopped waiting. It updates the in-memory lock and puts the version
// from before the request into preVersions, so this run restarts the services
// that watch them. The entries stay on disk until settleHelperRequests.
func reconcileHelperRequests(ctx context.Context, logger *slog.Logger, lf *genvfile.LockFile, lockPath string, preVersions map[string]string) (upgraded []genvfile.LockedPackage, settled []helperPending) {
	if lf == nil {
		return nil, nil
	}
	journal, err := readHelperJournal(lockPath)
	if err == nil {
		// If this fails, the requests in this lock's own journal still count.
		journal, err = importLegacyPending(logger, lf, lockPath, journal)
	}
	if err != nil && logger != nil {
		logger.Warn("updates.apply.helper_pending", slog.Any("err", err))
	}
	pending := journal.Requests
	ctx, cancel := helperCallContext(ctx)
	defer cancel()
	giveUp := func(p helperPending, reason string) {
		settled = append(settled, p)
		if logger != nil {
			logger.Warn("updates.apply.helper_pending", slog.String("id", p.ID), slog.String("manager", p.Manager), slog.String("reason", reason))
		}
	}
	versions := installedVersions(ctx, pending)
	for n, p := range pending {
		age := time.Since(p.SentAt)
		i := slices.IndexFunc(lf.Packages, func(lp genvfile.LockedPackage) bool {
			return lp.ID == p.ID && lp.Manager == p.Manager && lp.PkgName == p.PkgName
		})
		if i < 0 {
			settled = append(settled, p) // no longer tracked
			continue
		}
		if ambiguousID(lf, p.ID) {
			// Restarts go by id and could look at the other package.
			if age > helperPendingAbandoned {
				giveUp(p, "this id is in the lock file more than once")
			} else if logger != nil {
				logger.Warn("updates.apply.helper_pending", slog.String("id", p.ID), slog.String("reason", "kept: this id is in the lock file more than once"))
			}
			continue
		}
		v := versions[n]
		switch v {
		case "":
			if ctx.Err() == nil && age > helperPendingAbandoned {
				giveUp(p, "the installed version cannot be read")
			}
		case p.From:
			if age > helperPendingMaxAge {
				giveUp(p, "an earlier helper request did not change this package")
			}
		default:
			lf.Packages[i].InstalledVersion = v
			if preVersions != nil {
				preVersions[p.ID] = p.From
			}
			upgraded = append(upgraded, lf.Packages[i])
			settled = append(settled, p)
			if logger != nil {
				logger.Info("updates.apply.helper", slog.String("id", p.ID), slog.String("manager", p.Manager), slog.String("result", "finished after the last run"))
			}
		}
	}
	return upgraded, settled
}

type helperFailedError struct {
	manager string
	reason  string
}

func errHelperFailed(manager, reason string) error {
	return helperFailedError{manager: manager, reason: reason}
}

func (e helperFailedError) Error() string {
	return "helper " + e.manager + ": " + e.reason
}

// probeHelperReachable pings the helper socket for preflight (read-only).
func probeHelperReachable(ctx context.Context) (socket string, reachable bool, note string) {
	sock, err := helperSocketPath()
	if err != nil || sock == "" {
		return "", false, "privileged helper not supported on this platform"
	}
	if _, err := os.Stat(sock); err != nil {
		return sock, false, "privileged helper socket not present (install/enable separately)"
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := helperCall(pingCtx, sock, helperserve.Request{Op: helperserve.OpPing})
	if err != nil {
		return sock, false, "privileged helper socket present but not reachable"
	}
	if resp.Result != helperserve.ResultPong {
		return sock, false, "privileged helper returned unexpected ping result"
	}
	return sock, true, "privileged helper reachable; elevation-skipped pacman/apt/dnf tracked packages may be delegated (root policy remains authority; pacman needs system.enabled because it is a full upgrade)"
}
