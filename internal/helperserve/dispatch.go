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
	resp := Response{V: ProtocolVersion, Op: req.Op}
	if req.V != ProtocolVersion {
		resp.Result = ResultDenied
		resp.Reason = "unsupported protocol version"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}

	pol, err := s.loadPolicy()
	if err != nil {
		// Do not leak policy-path or validation details to unauthenticated peers.
		resp.Result = ResultDenied
		resp.Reason = "policy unavailable"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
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
	case OpApplyTracked:
		return s.applyTracked(ctx, peer, pol, req)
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
	resp := Response{V: ProtocolVersion, Op: OpApplyTracked}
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
	allowed := intersect(req.Packages, p.Tracked.Packages)
	if len(allowed) == 0 {
		resp.Result = ResultDenied
		resp.Reason = "no allowlisted packages"
		_ = s.audit(peer, req.Op, resp.Result, resp.Reason, nil)
		return resp
	}
	if len(allowed) != len(req.Packages) {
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

	return s.runMutating(ctx, peer, pol, OpApplyTracked, plans, map[string]any{
		"manager":  req.Manager,
		"packages": allowed,
	})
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
	return s.runMutating(ctx, peer, pol, OpApplySystem, plans, map[string]any{"system": true})
}

func (s *Server) runMutating(ctx context.Context, peer uint32, pol helperpolicy.Validated, op string, plans [][]string, detail map[string]any) Response {
	resp := Response{V: ProtocolVersion, Op: op}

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

	for _, argv := range plans {
		if err := s.cfg.Run(ctx, argv); err != nil {
			resp.Result = ResultFailed
			resp.Reason = capReason(err.Error())
			_ = s.audit(peer, op, resp.Result, resp.Reason, detail)
			return resp
		}
	}

	if p.Restart.Mode == "services" {
		for _, svc := range p.Restart.Services {
			if err := s.cfg.Restart(ctx, svc); err != nil {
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
		resp.OK = false
		resp.Result = ResultFailed
		resp.Reason = "audit: " + capReason(err.Error())
		resp.Detail = nil
		return resp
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
