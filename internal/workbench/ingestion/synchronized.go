package ingestion

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Synchronized checks one database snapshot for a completed, unexpired inventory
// of every configured source and no outstanding document work. It is a runtime
// progress assertion, not an authorization grant or a reason to retain old ACLs.
// The caller must bind revision to the current configuration and credentials.
func (q Queue) Synchronized(ctx context.Context, revision string, sources []string) (bool, error) {
	if q.KnowledgeUID == "" || len(sources) == 0 || len(sources) > 64 {
		return false, errors.New("invalid synchronization scope")
	}
	seen := make(map[string]bool, len(sources))
	for _, source := range sources {
		if seen[source] || !q.valid(Key{q.KnowledgeUID, source, inventoryIdentity}, revision) {
			return false, errors.New("invalid synchronization source")
		}
		seen[source] = true
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ready bool
	err := q.Pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM workbench_discovery
  WHERE tenant=$1 AND knowledge_uid=$2 AND source=ANY($4::text[])
    AND revision=$3 AND complete AND next_at>statement_timestamp())=cardinality($4::text[])
 AND NOT EXISTS (SELECT 1 FROM workbench_ingestion
  WHERE tenant=$1 AND knowledge_uid=$2 AND source=ANY($4::text[]) AND state<>'complete')`,
		q.Tenant, q.KnowledgeUID, revision, sources).Scan(&ready)
	if err != nil {
		return false, fmt.Errorf("ingestion: synchronization progress: %w", err)
	}
	return ready, nil
}
