//go:build unix

package helperserve

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/securefs"
)

func (s *Server) dispatch(ctx context.Context, peer uint32, req Request) Response {
	// Both are written to the audit log, also when they are refused.
	req.Op, req.Manager = capName(req.Op), capName(req.Manager)
	resp := Response{V: ProtocolVersion, Op: req.Op}
	pol, err := s.loadPolicy()
	if err != nil {
		// Do not leak policy-path or validation details to unauthenticated peers.
		// Do not audit either: without a policy the peer cannot be authenticated.
		resp.Result = ResultDenied
		resp.Reason = "policy unavailable"
		return resp
	}
	p := pol.Policy()
	if peer != p.Caller.UID {
		resp.Result = ResultDenied
		resp.Reason = "caller uid mismatch"
		// Do not audit UID mismatches: the socket is world-writable, and
		// client-controlled ops would let any local user fill the root audit log.
		return resp
	}
	if req.V != ProtocolVersion {
		resp.Result = ResultDenied
		resp.Reason = "unsupported protocol version"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}

	switch req.Op {
	case OpPing:
		resp.OK = true
		resp.Result = ResultPong
		return resp
	case OpStatus:
		sum := pol.Summary()
		detail, _ := json.Marshal(sum)
		resp.OK = true
		resp.Result = ResultApplied
		resp.Detail = detail
		return resp
	case OpApplyTracked, OpApplyPacman:
		return s.applyTracked(ctx, peer, pol, req)
	case OpRefreshIndex:
		return s.refreshIndex(ctx, peer, pol, req)
	case OpApplySystem:
		return s.applySystem(ctx, peer, pol)
	default:
		resp.Result = ResultDenied
		resp.Reason = "unknown op"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}
}

func (s *Server) applyTracked(ctx context.Context, peer uint32, pol helperpolicy.Validated, req Request) Response {
	resp := Response{V: ProtocolVersion, Op: req.Op}
	p := pol.Policy()
	if !p.Tracked.Enabled {
		resp.Result = ResultDenied
		resp.Reason = "tracked scope disabled"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}
	if !slices.Contains(p.Tracked.Managers, req.Manager) {
		resp.Result = ResultDenied
		resp.Reason = "manager not allowlisted"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, map[string]any{"manager": req.Manager})
		return resp
	}
	if (req.Op == OpApplyPacman) != (req.Manager == "pacman") {
		resp.Result = ResultDenied
		resp.Reason = "pacman packages use " + OpApplyPacman
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, map[string]any{"manager": req.Manager})
		return resp
	}
	if req.Manager == "pacman" && !p.System.Enabled {
		resp.Result = ResultDenied
		resp.Reason = "pacman needs system.enabled: Arch does not support partial upgrades"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, map[string]any{"manager": req.Manager})
		return resp
	}
	allowed := intersect(req.Packages, p.Tracked.Packages)
	if len(allowed) == 0 {
		resp.Result = ResultDenied
		resp.Reason = "no allowlisted packages"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}
	if slices.ContainsFunc(req.Packages, func(pkg string) bool { return !slices.Contains(allowed, pkg) }) {
		resp.Result = ResultDenied
		resp.Reason = "package not allowlisted"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, map[string]any{"requested": len(req.Packages), "allowed": len(allowed)})
		return resp
	}

	inWindow, err := p.WindowContains(s.cfg.Now())
	if err != nil {
		resp.Result = ResultFailed
		resp.Reason = "window: " + capReason(err.Error())
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}
	if !inWindow {
		resp.OK = true
		resp.Result = ResultDeferred
		resp.Reason = "outside maintenance window"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, map[string]any{"manager": req.Manager, "packages": allowed})
		return resp
	}

	plans, err := planTracked(req.Manager, allowed)
	if err != nil {
		resp.Result = ResultDenied
		resp.Reason = capReason(err.Error())
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}

	detail := map[string]any{"manager": req.Manager, "packages": allowed}
	if req.Manager == "pacman" {
		detail["system"] = true // pacman -Syu upgrades everything
	}
	return s.runMutating(ctx, peer, pol, req.Op, plans, true, detail)
}

func (s *Server) applySystem(ctx context.Context, peer uint32, pol helperpolicy.Validated) Response {
	resp := Response{V: ProtocolVersion, Op: OpApplySystem}
	p := pol.Policy()
	if !p.System.Enabled {
		resp.Result = ResultDenied
		resp.Reason = "system scope disabled"
		_ = s.audit(peer, OpApplySystem, resp.Result, resp.Reason, nil)
		return resp
	}
	inWindow, err := p.WindowContains(s.cfg.Now())
	if err != nil {
		resp.Result = ResultFailed
		resp.Reason = "window: " + capReason(err.Error())
		_ = s.audit(peer, OpApplySystem, resp.Result, resp.Reason, nil)
		return resp
	}
	if !inWindow {
		resp.OK = true
		resp.Result = ResultDeferred
		resp.Reason = "outside maintenance window"
		_ = s.audit(peer, OpApplySystem, resp.Result, resp.Reason, nil)
		return resp
	}
	plans, err := planSystem(s.cfg.Layout.OS, s.cfg.LookPath)
	if err != nil {
		resp.Result = ResultFailed
		resp.Reason = capReason(err.Error())
		_ = s.audit(peer, OpApplySystem, resp.Result, resp.Reason, nil)
		return resp
	}
	return s.runMutating(ctx, peer, pol, OpApplySystem, plans, true, map[string]any{"system": true})
}

// refreshIndex refreshes the package index of one allowlisted manager. The argv
// is fixed, the maintenance window applies, and no service is restarted.
func (s *Server) refreshIndex(ctx context.Context, peer uint32, pol helperpolicy.Validated, req Request) Response {
	resp := Response{V: ProtocolVersion, Op: OpRefreshIndex}
	p := pol.Policy()
	deny := func(result, reason string) Response {
		resp.Result, resp.Reason = result, reason
		_ = s.audit(peer, OpRefreshIndex, result, reason, map[string]any{"manager": req.Manager})
		return resp
	}
	if !p.Tracked.Enabled {
		return deny(ResultDenied, "tracked scope disabled")
	}
	if !slices.Contains(p.Tracked.Managers, req.Manager) {
		return deny(ResultDenied, "manager not allowlisted")
	}
	if len(req.Packages) > 0 {
		return deny(ResultDenied, "packages not accepted")
	}
	inWindow, err := p.WindowContains(s.cfg.Now())
	if err != nil {
		return deny(ResultFailed, "window: "+capReason(err.Error()))
	}
	if !inWindow {
		resp.OK = true
		return deny(ResultDeferred, "outside maintenance window")
	}
	plan, err := planRefresh(req.Manager)
	if err != nil {
		return deny(ResultDenied, capReason(err.Error()))
	}
	return s.runMutating(ctx, peer, pol, OpRefreshIndex, [][]string{plan}, false, map[string]any{"manager": req.Manager})
}

// runMutating runs fixed argv templates under the update lock. A failed result
// does not mean nothing changed: an earlier command may have finished.
func (s *Server) runMutating(ctx context.Context, peer uint32, pol helperpolicy.Validated, op string, plans [][]string, restart bool, detail map[string]any) Response {
	resp := Response{V: ProtocolVersion, Op: op}

	if ctx.Err() != nil {
		resp.Result = ResultDenied
		resp.Reason = "helper is stopping"
		_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
		return resp
	}
	lock, err := s.holdUpdateLock()
	if err != nil {
		if errors.Is(err, securefs.ErrLockHeld) {
			resp.Result = ResultDenied
			resp.Reason = "update lock held"
			_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
			return resp
		}
		resp.Result = ResultFailed
		resp.Reason = "lock: " + capReason(err.Error())
		_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
		return resp
	}
	defer func() { _ = lock.Release(false) }()

	// Re-authorize after acquiring the lock.
	pol2, err := s.loadPolicy()
	if err != nil {
		resp.Result = ResultFailed
		resp.Reason = "policy: " + capReason(err.Error())
		_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
		return resp
	}
	if pol2.SHA256() != pol.SHA256() {
		resp.Result = ResultDenied
		resp.Reason = "policy changed"
		_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
		return resp
	}
	p := pol2.Policy()
	if peer != p.Caller.UID {
		resp.Result = ResultDenied
		resp.Reason = "caller uid mismatch"
		_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
		return resp
	}

	// Record the intent first. If the audit log cannot be written, nothing runs.
	if err := s.audit(peer, op, ResultStarted, "", detail); err != nil {
		resp.Result = ResultFailed
		resp.Reason = "audit: " + capReason(err.Error())
		return resp
	}

	for _, argv := range plans {
		if err := s.cfg.Run(ctx, argv); err != nil {
			resp.Result = ResultFailed
			resp.Reason = capReason(err.Error())
			_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
			return resp
		}
	}

	if restart && p.Restart.Mode == "services" {
		for _, svc := range p.Restart.Services {
			// The upgrade is done, so its restarts run even during a shutdown.
			if err := s.cfg.Restart(context.WithoutCancel(ctx), svc); err != nil {
				resp.Result = ResultFailed
				resp.Reason = "restart: " + capReason(err.Error())
				detail["restart"] = svc
				_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
				return resp
			}
		}
	}

	resp.OK = true
	resp.Result = ResultApplied
	if b, err := json.Marshal(detail); err == nil {
		resp.Detail = b
	}
	if err := s.audit(peer, op, resp.Result, "", detail); err != nil {
		// The update is done and its start is on record. Reporting it as
		// failed would leave the caller's lock and services out of date.
		resp.Reason = "audit: " + capReason(err.Error())
	}
	return resp
}

func (s *Server) audit(uid uint32, op, result, reason string, detail any) error {
	return appendAudit(s.cfg.Layout, s.cfg.TrustedUID, s.cfg.TrustedGID, AuditEvent{
		Time:   s.cfg.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"),
		Op:     op,
		Result: result,
		UID:    uid,
		Reason: reason,
		Detail: detail,
	})
}

func capName(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

func intersect(want, allow []string) []string {
	set := map[string]bool{}
	for _, a := range allow {
		set[a] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, w := range want {
		if set[w] && !seen[w] {
			out = append(out, w)
			seen[w] = true
		}
	}
	return out
}
