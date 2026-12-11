//go:build !unix

package main

import (
	"context"
	"log/slog"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/resolver"
)

type helperDelegateResult struct {
	Upgraded []genvfile.LockedPackage
	Deferred []resolver.SkippedPackage
	Skipped  []resolver.SkippedPackage
	Errors   []error
}

func applyHelperDelegations(_ context.Context, _ *slog.Logger, skipped []resolver.SkippedPackage, _ []resolver.UpgradeAction, _ *genvfile.LockFile, _ string) helperDelegateResult {
	return helperDelegateResult{Skipped: skipped}
}

func probeHelperReachable(_ context.Context) (socket string, reachable bool, note string) {
	return "", false, "privileged helper is unix-only"
}
