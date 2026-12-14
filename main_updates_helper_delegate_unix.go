//go:build unix

package main

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/ks1686/genv/internal/adapter"
	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/helperclient"
	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperserve"
	"github.com/ks1686/genv/internal/resolver"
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

	for _, mgr := range order {
		b := batches[mgr]
		resp, err := helperCall(ctx, socket, helperserve.Request{
			Op:       helperserve.OpApplyTracked,
			Manager:  b.manager,
			Packages: b.pkgs,
		})
		if err != nil {
			if logger != nil {
				logger.Info("updates.apply.helper",
					slog.String("manager", b.manager),
					slog.String("result", "unreachable"),
					slog.String("reason", sanitizeAndBoundUpdatesDiagnostic(err.Error(), updatesDiagnosticLimit)),
				)
			}
			out.Skipped = append(out.Skipped, b.skips...)
			continue
		}
		switch resp.Result {
		case helperserve.ResultApplied:
			upgraded := refreshHelperVersions(b.lps)
			out.Upgraded = append(out.Upgraded, upgraded...)
			if logger != nil {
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
			for _, sk := range b.skips {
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

func refreshHelperVersions(lps []genvfile.LockedPackage) []genvfile.LockedPackage {
	out := make([]genvfile.LockedPackage, len(lps))
	copy(out, lps)
	for i := range out {
		mgr := adapter.ByName(out[i].Manager)
		if mgr == nil {
			continue
		}
		if v, err := mgr.QueryVersion(out[i].PkgName); err == nil && v != "" {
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
