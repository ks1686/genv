//go:build unix

// Package helperserve is the privileged update helper daemon (#248 part 2).
package helperserve

import "encoding/json"

const (
	// ProtocolVersion is the only request/response schema this daemon accepts.
	ProtocolVersion = 1

	OpPing         = "ping"
	OpStatus       = "status"
	OpApplyTracked = "apply-tracked"
	// OpApplyPacman is a full pacman upgrade for a tracked pacman package. It has
	// its own name so that a v4.8.0 helper, which would do a partial upgrade,
	// refuses it.
	OpApplyPacman = "apply-pacman"
	OpApplySystem = "apply-system"
	// OpRefreshIndex refreshes one allowlisted manager's package index, so the
	// caller plans from current data. It installs nothing.
	OpRefreshIndex = "refresh-index"

	ResultPong     = "pong"
	ResultApplied  = "applied"
	ResultDeferred = "deferred"
	ResultDenied   = "denied"
	ResultFailed   = "failed"
	// ResultStarted appears only in the audit log, before a root command runs.
	ResultStarted = "started"
)

// Request is one framed client message. Unknown fields are rejected.
type Request struct {
	V        int      `json:"v"`
	Op       string   `json:"op"`
	Manager  string   `json:"manager,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

// Response is one framed server message.
type Response struct {
	V      int             `json:"v"`
	OK     bool            `json:"ok"`
	Result string          `json:"result"`
	Op     string          `json:"op,omitempty"`
	Reason string          `json:"reason,omitempty"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

func decodeRequest(raw []byte) (Request, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Request{}, err
	}
	allowed := map[string]bool{"v": true, "op": true, "manager": true, "packages": true}
	for k := range probe {
		if !allowed[k] {
			return Request{}, errUnknownField(k)
		}
	}
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return Request{}, err
	}
	return req, nil
}

type fieldError string

func (e fieldError) Error() string { return string(e) }

func errUnknownField(k string) error {
	if len(k) > 64 {
		k = k[:64]
	}
	return fieldError("unknown field " + k)
}
