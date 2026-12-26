//go:build !unix

package main

import (
	"context"
	"log/slog"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

type helperDelegateResult struct {
	Upgraded []genvfile.LockedPackage
	Deferred []resolver.SkippedPackage
	Skipped  []resolver.SkippedPackage
	Errors   []error

	LockChanged         bool
	settled, unanswered []helperPending
}

type helperPending struct{}

func applyHelperDelegations(_ context.Context, _ *slog.Logger, skipped []resolver.SkippedPackage, _ []resolver.UpgradeAction, _ *genvfile.LockFile, _ string) helperDelegateResult {
	return helperDelegateResult{Skipped: skipped}
}

func refreshIndexesViaHelper(_ context.Context, _ *slog.Logger, _ *schema.GenvFile, _ *genvfile.LockFile, _ output.UpgradeFilters) []resolver.SkippedPackage {
	return nil
}

func addSkips(skipped, _ []resolver.SkippedPackage, _ []string) []resolver.SkippedPackage {
	return skipped
}

func settleHelperRequests(_ *slog.Logger, _, _ []helperPending) {
}

func reconcileHelperRequests(_ *slog.Logger, _ *genvfile.LockFile, _ string, _ map[string]string) ([]genvfile.LockedPackage, []helperPending) {
	return nil, nil
}

func probeHelperReachable(_ context.Context) (socket string, reachable bool, note string) {
	return "", false, "privileged helper is unix-only"
}
