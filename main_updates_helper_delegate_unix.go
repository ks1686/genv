//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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
}

type helperBatch struct {
	manager string
	pkgs    []string
	lps     []genvfile.LockedPackage
	skips   []resolver.SkippedPackage
}

// helperAllowlist asks the helper which managers and packages root allows.
// It only keeps requests narrow; the helper checks every request itself.
func helperAllowlist(ctx context.Context, socket string) (helperpolicy.TrackedSummary, error) {
	resp, err := helperCall(ctx, socket, helperserve.Request{Op: helperserve.OpStatus})
	if err != nil {
		return helperpolicy.TrackedSummary{}, err
	}
	if !resp.OK {
		return helperpolicy.TrackedSummary{}, fmt.Errorf("helper %s: %s", resp.Result, resp.Reason)
	}
	var sum helperpolicy.Summary
	if err := json.Unmarshal(resp.Detail, &sum); err != nil {
		return helperpolicy.TrackedSummary{}, fmt.Errorf("helper status: %w", err)
	}
	return sum.Tracked, nil
}

func helperAllows(allow helperpolicy.TrackedSummary, manager, pkg string) bool {
	return allow.Enabled && slices.Contains(allow.Managers, manager) && slices.Contains(allow.Packages, pkg)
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

// refreshIndexesViaHelper refreshes the package indexes the worker cannot
// refresh without elevation. Without it, planning reads stale lists and never
// finds the updates the helper could apply. Only managers with a tracked,
// allowlisted package are refreshed.
func refreshIndexesViaHelper(ctx context.Context, logger *slog.Logger, spec *schema.GenvFile, lf *genvfile.LockFile, filters output.UpgradeFilters) {
	socket, err := helperSocketPath()
	if err != nil || socket == "" {
		return
	}
	if _, err := os.Stat(socket); err != nil {
		return
	}
	kept, _, _, err := upgrade.ApplyFilters(spec, lf, filters)
	if err != nil || !slices.ContainsFunc(kept, func(lp genvfile.LockedPackage) bool { return helperManagerOK(lp.Manager) }) {
		return
	}
	if resolver.PrivilegeProbe() {
		return // the planner refreshes these itself
	}
	allow, err := helperAllowlist(ctx, socket)
	if err != nil {
		logHelperUnreachable(logger, helperserve.OpStatus, err)
		return
	}
	done := map[string]bool{}
	for _, lp := range kept {
		if done[lp.Manager] || !helperManagerOK(lp.Manager) || !helperAllows(allow, lp.Manager, lp.PkgName) {
			continue
		}
		done[lp.Manager] = true
		callCtx, cancel := context.WithTimeout(ctx, resolver.DefaultIndexRefreshTimeout)
		resp, err := helperCall(callCtx, socket, helperserve.Request{Op: helperserve.OpRefreshIndex, Manager: lp.Manager})
		cancel()
		if err != nil {
			logHelperUnreachable(logger, helperserve.OpRefreshIndex, err)
			continue
		}
		if logger != nil {
			logger.Info("updates.check.helper_refresh",
				slog.String("manager", lp.Manager),
				slog.String("result", resp.Result),
				slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(resp.Reason, updatesDiagnosticLimit)),
			)
		}
	}
}

// applyHelperDelegations tries the privileged helper for elevation-skipped
// pacman/apt/dnf packages. Policy on the helper remains authority. Missing
// socket or dial failure leaves the original elevation skips unchanged.
// Never calls apply-system.
func applyHelperDelegations(ctx context.Context, logger *slog.Logger, skipped []resolver.SkippedPackage, actions []resolver.UpgradeAction, lf *genvfile.LockFile, lockPath string) helperDelegateResult {
	out := helperDelegateResult{}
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

	for _, mgr := range order {
		// One package outside the policy must not block the allowed ones.
		b, refused := batches[mgr].split(allow)
		out.Skipped = append(out.Skipped, refused...)
		if len(b.pkgs) == 0 {
			continue
		}
		resp, err := helperCall(ctx, socket, helperserve.Request{
			Op:       helperserve.OpApplyTracked,
			Manager:  b.manager,
			Packages: b.pkgs,
		})
		if err != nil {
			logHelperUnreachable(logger, helperserve.OpApplyTracked, err)
			if errors.Is(err, helperclient.ErrNoResponse) {
				// The helper may still finish this. The next run checks.
				rememberHelperRequest(logger, lockPath, b.lps)
			}
			out.Skipped = append(out.Skipped, b.skips...)
			continue
		}
		switch resp.Result {
		case helperserve.ResultApplied:
			upgraded := refreshHelperVersions(b.lps)
			out.Upgraded = append(out.Upgraded, upgraded...)
			if logger != nil {
				if resp.Reason != "" {
					logger.Warn("updates.apply.helper", slog.String("manager", b.manager), slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(resp.Reason, updatesDiagnosticLimit)))
				}
				for _, lp := range upgraded {
					logger.Info("updates.apply.helper",
						slog.String("id", lp.ID),
						slog.String("manager", lp.Manager),
						slog.String("result", helperserve.ResultApplied),
					)
				}
			}
		case helperserve.ResultDeferred:
			for _, sk := range b.skips {
				sk.Reason = "helper deferred: " + resp.Reason
				out.Deferred = append(out.Deferred, sk)
			}
			if logger != nil {
				logger.Info("updates.apply.deferred",
					slog.String("manager", b.manager),
					slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(resp.Reason, updatesDiagnosticLimit)),
				)
			}
		case helperserve.ResultDenied:
			for _, sk := range b.skips {
				sk.Reason = "helper denied: " + resp.Reason
				out.Skipped = append(out.Skipped, sk)
			}
		case helperserve.ResultFailed:
			reason := sanitizeAndBoundUpdatesDiagnostic(resp.Reason, updatesDiagnosticLimit)
			out.Errors = append(out.Errors, errHelperFailed(b.manager, reason))
			// Some or all packages may have changed before the failure.
			after := refreshHelperVersions(b.lps)
			for i, sk := range b.skips {
				if after[i].InstalledVersion != b.lps[i].InstalledVersion {
					out.Upgraded = append(out.Upgraded, after[i])
					continue
				}
				sk.Reason = "helper failed: " + reason
				out.Skipped = append(out.Skipped, sk)
			}
		default:
			for _, sk := range b.skips {
				sk.Reason = "helper: unexpected result " + resp.Result
				out.Skipped = append(out.Skipped, sk)
			}
		}
	}

	out.Skipped = append(out.Skipped, leftover...)
	// Mutate the in-memory lock only. The caller (updatesRunOnceBody) already
	// holds genvfile.LockMutation and is responsible for WriteLock.
	if len(out.Upgraded) > 0 && lf != nil {
		applyHelperLockVersions(lf, out.Upgraded)
	}
	return out
}

// split separates the packages root allows from the ones it does not.
func (b *helperBatch) split(allow helperpolicy.TrackedSummary) (*helperBatch, []resolver.SkippedPackage) {
	kept := &helperBatch{manager: b.manager}
	var refused []resolver.SkippedPackage
	for i, pkg := range b.pkgs {
		if !helperAllows(allow, b.manager, pkg) {
			sk := b.skips[i]
			sk.Reason = "helper denied: not in the root policy"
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
	mgr := adapter.ByName(manager)
	if mgr == nil {
		return "", fmt.Errorf("unknown manager %q", manager)
	}
	return mgr.QueryVersion(pkg)
}

// helperPendingMaxAge is how long an unanswered request is followed up. The
// helper has long finished or failed by then.
const helperPendingMaxAge = 24 * time.Hour

// helperPending is one package from a request the helper never answered.
type helperPending struct {
	Lock    string    `json:"lock"`
	ID      string    `json:"id"`
	Manager string    `json:"manager"`
	PkgName string    `json:"pkgName"`
	SentAt  time.Time `json:"sentAt"`
}

func helperPendingPath() (string, error) {
	dir, err := genvfile.DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "updates-helper-pending.json"), nil
}

func readHelperPending() []helperPending {
	path, err := helperPendingPath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []helperPending
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

func writeHelperPending(pending []helperPending) error {
	path, err := helperPendingPath()
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func rememberHelperRequest(logger *slog.Logger, lockPath string, lps []genvfile.LockedPackage) {
	if lockPath == "" {
		return
	}
	pending := readHelperPending()
	for _, lp := range lps {
		pending = slices.DeleteFunc(pending, func(p helperPending) bool { return p.Lock == lockPath && p.ID == lp.ID })
		pending = append(pending, helperPending{Lock: lockPath, ID: lp.ID, Manager: lp.Manager, PkgName: lp.PkgName, SentAt: time.Now().UTC()})
	}
	if err := writeHelperPending(pending); err != nil && logger != nil {
		logger.Warn("updates.apply.helper_pending", slog.Any("err", err))
	}
}

// reconcileHelperRequests finds packages an earlier, unanswered request did
// upgrade after the worker stopped waiting. It updates the in-memory lock and
// returns them, so this run restarts the services that watch them.
func reconcileHelperRequests(logger *slog.Logger, lf *genvfile.LockFile, lockPath string) []genvfile.LockedPackage {
	pending := readHelperPending()
	if len(pending) == 0 || lf == nil {
		return nil
	}
	var keep []helperPending
	var upgraded []genvfile.LockedPackage
	for _, p := range pending {
		if time.Since(p.SentAt) > helperPendingMaxAge {
			continue
		}
		if p.Lock != lockPath {
			keep = append(keep, p)
			continue
		}
		i := slices.IndexFunc(lf.Packages, func(lp genvfile.LockedPackage) bool {
			return lp.ID == p.ID && lp.Manager == p.Manager && lp.PkgName == p.PkgName
		})
		if i < 0 {
			continue
		}
		v, err := helperQueryVersion(p.Manager, p.PkgName)
		if err != nil || v == "" || v == lf.Packages[i].InstalledVersion {
			keep = append(keep, p)
			continue
		}
		lf.Packages[i].InstalledVersion = v
		upgraded = append(upgraded, lf.Packages[i])
		if logger != nil {
			logger.Info("updates.apply.helper", slog.String("id", p.ID), slog.String("manager", p.Manager), slog.String("result", "finished after the last run"))
		}
	}
	if err := writeHelperPending(keep); err != nil && logger != nil {
		logger.Warn("updates.apply.helper_pending", slog.Any("err", err))
	}
	return upgraded
}

func refreshHelperVersions(lps []genvfile.LockedPackage) []genvfile.LockedPackage {
	out := make([]genvfile.LockedPackage, len(lps))
	copy(out, lps)
	for i := range out {
		if v, err := helperQueryVersion(out[i].Manager, out[i].PkgName); err == nil && v != "" {
			out[i].InstalledVersion = v
		}
	}
	return out
}

func applyHelperLockVersions(lf *genvfile.LockFile, upgraded []genvfile.LockedPackage) {
	idx := make(map[string]int, len(lf.Packages))
	for i, lp := range lf.Packages {
		idx[lp.ID] = i
	}
	for _, u := range upgraded {
		if i, ok := idx[u.ID]; ok {
			lf.Packages[i].InstalledVersion = u.InstalledVersion
		}
	}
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
	return sock, true, "privileged helper reachable; elevation-skipped pacman/apt/dnf tracked packages may be delegated (root policy remains authority; system upgrades are not timer-driven)"
}
