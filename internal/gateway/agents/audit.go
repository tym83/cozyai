package agents

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/tym83/cozyai/internal/audit"
)

// AEPAudit adapts the shared durable client; payloads never enter its schema.
type AEPAudit struct{ Client *audit.Client }

func (a AEPAudit) Record(_ context.Context, e Event) error {
	if a.Client == nil {
		return ErrUnavailable
	}
	actor := e.Subject
	if actor == "" {
		actor = e.KeyID
	}
	return a.Client.Append(audit.Event{ID: e.ID + "/" + e.Phase + "/" + e.Resource, Time: e.Time.UTC().Format(time.RFC3339Nano), Source: "cozyai.agents", Action: "agent." + e.Phase, Actor: actor, Organization: e.Tenant, Resource: e.Resource, Details: audit.Details{RequestID: e.ID, KeyID: e.KeyID, Policy: e.Agent, Result: e.Outcome}})
}

// ReplayAudit drains all replica directories on the shared durable PVC. New
// replicas must recover audit left by terminated pods. Concurrent delivery is
// intentionally at least once; the receiver deduplicates stable event IDs.
func ReplayAudit(ctx context.Context, root, endpoint, token string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name(), "agent-audit")
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		c, err := audit.New(dir, endpoint, token)
		if err != nil {
			return err
		}
		if err = c.Flush(ctx); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
