//go:build unix

package main

import (
	"context"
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
	// LockChanged is set when the in-memory lock differs from the one on disk.
	LockChanged bool
	// settled requests need no follow-up once the lock is saved and services
	// are restarted. unanswered ones may still be running.
	settled    []helperPending
	unanswered []helperPending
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
var helperUserOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// pacmanOutdated lists outdated packages without touching the system database.
// Refreshing that one without a full upgrade would set up a partial upgrade.
// checkupdates (pacman-contrib) exits 2 when there is nothing to update.
func pacmanOutdated(ctx context.Context) (map[string]bool, error) {
	out, err := helperUserOutput(ctx, "checkupdates")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
			return nil, nil
		}
		return nil, err
	}
	names := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) > 0 {
			names[f[0]] = true
		}
	}
	return names, nil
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
func refreshIndexesViaHelper(ctx context.Context, logger *slog.Logger, spec *schema.GenvFile, lf *genvfile.LockFile, filters output.UpgradeFilters) []resolver.SkippedPackage {
	socket, err := helperSocketPath()
	if err != nil || socket == "" {
		return nil
	}
	if _, err := os.Stat(socket); err != nil {
		return nil
	}
	kept, _, _, err := upgrade.ApplyFilters(spec, lf, filters)
	if err != nil || !slices.ContainsFunc(kept, func(lp genvfile.LockedPackage) bool { return helperManagerOK(lp.Manager) }) {
		return nil
	}
	if resolver.PrivilegeProbe() {
		return nil // the planner refreshes these itself
	}
	allow, err := helperAllowlist(ctx, socket)
	if err != nil {
		logHelperUnreachable(logger, helperserve.OpStatus, err)
		return nil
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
	if len(byManager["apt"]) > 0 {
		resp, err := helperCall(callCtx, socket, helperserve.Request{Op: helperserve.OpRefreshIndex, Manager: "apt"})
		if err != nil {
			logHelperUnreachable(logger, helperserve.OpRefreshIndex, err)
		} else {
			report("apt", resp.Result, resp.Reason)
		}
	}
	if len(byManager["dnf"]) > 0 {
		if _, err := helperUserOutput(callCtx, "dnf", "-q", "makecache", "--refresh"); err != nil {
			report("dnf", helperserve.ResultFailed, err.Error())
		} else {
			report("dnf", helperserve.ResultApplied, "")
		}
	}
	var extra []resolver.SkippedPackage
	if len(byManager["pacman"]) > 0 {
		outdated, err := pacmanOutdated(callCtx)
		if err != nil {
			report("pacman", helperserve.ResultFailed, "checkupdates (pacman-contrib): "+err.Error())
		}
		for _, lp := range byManager["pacman"] {
			if outdated[lp.PkgName] {
				extra = append(extra, resolver.SkippedPackage{ID: lp.ID, Manager: lp.Manager, Reason: resolver.UnattendedElevationReason})
			}
		}
	}
	return extra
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
		watch := b.watch(lf)
		before := make([]helperPending, len(watch))
		for i, lp := range watch {
			from := lp.InstalledVersion
			if v, err := helperQueryVersion(lp.Manager, lp.PkgName); err == nil && v != "" {
				from = v
			}
			before[i] = helperPending{Lock: lockPath, ID: lp.ID, Manager: lp.Manager, PkgName: lp.PkgName, From: from, SentAt: time.Now().UTC()}
		}
		// Record the request first. This process can be stopped at any point
		// after sending it, while the helper carries on.
		if err := rememberHelperRequests(before); err != nil {
			for _, sk := range b.skips {
				sk.Reason = "helper: could not record the request"
				out.Skipped = append(out.Skipped, sk)
			}
			out.Errors = append(out.Errors, fmt.Errorf("helper %s: record request: %w", b.manager, err))
			continue
		}
		callCtx, cancel := helperCallContext(ctx)
		resp, err := helperCall(callCtx, socket, helperserve.Request{
			Op:       helperserve.OpApplyTracked,
			Manager:  b.manager,
			Packages: b.uniquePkgs(),
		})
		cancel()
		if err != nil {
			// The helper may still finish this. The next run checks.
			logHelperUnreachable(logger, helperserve.OpApplyTracked, err)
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
				v, err := helperQueryVersion(lp.Manager, lp.PkgName)
				if err != nil || v == "" {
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
				if logger != nil {
					logger.Info("updates.apply.helper",
						slog.String("id", lp.ID),
						slog.String("manager", lp.Manager),
						slog.String("result", helperserve.ResultApplied),
					)
				}
			}
		case helperserve.ResultDeferred:
			out.settled = append(out.settled, before...)
			for _, sk := range b.skips {
				sk.Reason = "helper deferred: " + resp.Reason
				out.Deferred = append(out.Deferred, sk)
			}
			if logger != nil {
				logger.Info("updates.apply.deferred", slog.String("manager", b.manager), slog.String("reason", reason))
			}
		case helperserve.ResultDenied:
			out.settled = append(out.settled, before...)
			for _, sk := range b.skips {
				sk.Reason = "helper denied: " + resp.Reason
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

// helperCallReserve is kept back from the run's budget, so a slow helper does
// not use up the time needed to save the lock and restart services.
const helperCallReserve = 60 * time.Second

func helperCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if d, ok := ctx.Deadline(); ok && time.Until(d) > 2*helperCallReserve {
		return context.WithDeadline(ctx, d.Add(-helperCallReserve))
	}
	return context.WithCancel(ctx)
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

// watch lists the tracked packages a request can change. A pacman request is a
// full upgrade, so that is every tracked package in the pacman database.
func (b *helperBatch) watch(lf *genvfile.LockFile) []genvfile.LockedPackage {
	out := slices.Clone(b.lps)
	if b.manager != "pacman" || lf == nil {
		return out
	}
	for _, lp := range lf.Packages {
		switch lp.Manager {
		case "pacman", "paru", "yay":
			if !slices.ContainsFunc(out, func(o genvfile.LockedPackage) bool { return o.ID == lp.ID }) {
				out = append(out, lp)
			}
		}
	}
	return out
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
	// helperPendingAbandoned drops entries nothing can resolve any more, such
	// as those of a deleted lock file.
	helperPendingAbandoned = 30 * 24 * time.Hour
)

// helperPending is one package from a request whose outcome is not settled:
// not answered yet, or answered but not yet saved and followed by restarts.
type helperPending struct {
	Lock    string    `json:"lock"`
	ID      string    `json:"id"`
	Manager string    `json:"manager"`
	PkgName string    `json:"pkgName"`
	From    string    `json:"from,omitempty"` // installed version before the request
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
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (p helperPending) same(o helperPending) bool { return p.Lock == o.Lock && p.ID == o.ID }

// rememberHelperRequests adds entries. An older entry for the same package keeps
// its From version, because its restart may still be owed.
func rememberHelperRequests(entries []helperPending) error {
	pending := readHelperPending()
	for _, e := range entries {
		if e.Lock == "" {
			continue
		}
		if i := slices.IndexFunc(pending, e.same); i >= 0 {
			if pending[i].From != "" {
				e.From = pending[i].From
			}
			pending[i] = e
			continue
		}
		pending = append(pending, e)
	}
	return writeHelperPending(pending)
}

// settleHelperRequests drops finished entries and keeps the unanswered ones,
// starting from the version they were sent with. Call it only after the lock is
// saved and the restart phase ran: until then the entries are the only record.
func settleHelperRequests(logger *slog.Logger, settled, unanswered []helperPending) {
	pending := readHelperPending()
	for _, e := range slices.Concat(settled, unanswered) {
		pending = slices.DeleteFunc(pending, e.same)
	}
	for _, e := range unanswered {
		if e.Lock != "" {
			pending = append(pending, e)
		}
	}
	if err := writeHelperPending(pending); err != nil && logger != nil {
		logger.Warn("updates.apply.helper_pending", slog.Any("err", err))
	}
}

// reconcileHelperRequests finds packages an earlier request did upgrade after
// the worker stopped waiting. It updates the in-memory lock and puts the version
// from before the request into preVersions, so this run restarts the services
// that watch them. The entries stay on disk until settleHelperRequests.
func reconcileHelperRequests(logger *slog.Logger, lf *genvfile.LockFile, lockPath string, preVersions map[string]string) (upgraded []genvfile.LockedPackage, settled []helperPending) {
	if lf == nil {
		return nil, nil
	}
	warn := func(p helperPending, reason string) {
		if logger != nil {
			logger.Warn("updates.apply.helper_pending", slog.String("id", p.ID), slog.String("manager", p.Manager), slog.String("reason", reason))
		}
	}
	for _, p := range readHelperPending() {
		age := time.Since(p.SentAt)
		if p.Lock != lockPath {
			if age > helperPendingAbandoned {
				settled = append(settled, p)
			}
			continue
		}
		i := slices.IndexFunc(lf.Packages, func(lp genvfile.LockedPackage) bool {
			return lp.ID == p.ID && lp.Manager == p.Manager && lp.PkgName == p.PkgName
		})
		if i < 0 {
			settled = append(settled, p) // no longer tracked
			continue
		}
		from := p.From
		if from == "" { // written by genv 4.8.0
			from = lf.Packages[i].InstalledVersion
		}
		v, err := helperQueryVersion(p.Manager, p.PkgName)
		switch {
		case err != nil || v == "":
			if age > helperPendingAbandoned {
				warn(p, "gave up: the installed version cannot be read")
				settled = append(settled, p)
			}
		case v == from:
			if age > helperPendingMaxAge {
				warn(p, "an earlier helper request did not change this package")
				settled = append(settled, p)
			}
		default:
			lf.Packages[i].InstalledVersion = v
			if preVersions != nil {
				preVersions[p.ID] = from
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
