//go:build unix

package helperserve

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/securefs"
)

// AuditEvent is one credential-redacted JSONL line.
type AuditEvent struct {
	Time   string `json:"time"`
	Op     string `json:"op"`
	Result string `json:"result"`
	UID    uint32 `json:"uid"`
	Reason string `json:"reason,omitempty"`
	Detail any    `json:"detail,omitempty"`
}

func appendAudit(l helperinstall.Layout, uid, gid uint32, ev AuditEvent) error {
	if ev.Time == "" {
		ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	parent := filepath.Dir(l.AuditLog)
	dir, _, err := securefs.EnsureDir(l.FSRoot(), l.Rel(parent), securefs.Want{
		UID: uid, GID: gid, Mode: 0o755, Kind: securefs.KindDir, ExactMode: true, ExactGID: true,
	})
	if err != nil {
		return fmt.Errorf("audit dir: %w", err)
	}
	defer func() { _ = dir.Close() }()
	return dir.AppendFile(filepath.Base(l.AuditLog), line, uid, gid)
}
