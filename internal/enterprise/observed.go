package enterprise

import (
	"context"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"sort"
	"time"
)

// ObserveUsage augments the Kubernetes inventory with API-issued keys and
// actual model calls, including shared provider models. Only attribution is
// read; HMACs, credentials and request content are never selected.
func ObserveUsage(ctx context.Context, pool *pgxpool.Pool, tenant string, since time.Time, inventory *Inventory) error {
	if tenant == "" || since.IsZero() {
		return fmt.Errorf("tenant and observation start are required")
	}
	systems := map[string]*api.AISystem{}
	for i := range inventory.Systems {
		systems[inventory.Systems[i].Name] = &inventory.Systems[i]
	}
	keys := map[string]bool{}
	models := map[string]bool{}
	for _, v := range inventory.Shadow.Keys {
		keys[v] = true
	}
	for _, v := range inventory.Shadow.Models {
		models[v] = true
	}
	rows, err := pool.Query(ctx, `SELECT id::text,aisystem,owner_kind,owner FROM api_keys WHERE tenant=$1 AND source='api' AND revoked_at IS NULL`, tenant)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, system, kind, owner string
		if err = rows.Scan(&id, &system, &kind, &owner); err != nil {
			rows.Close()
			return err
		}
		if s := systems[system]; s == nil {
			keys[id] = true
		} else {
			s.Status.Relationships = append(s.Status.Relationships, api.AIRelationship{Kind: "APIKey", Name: id, Relation: "caller", Target: kind + "/" + owner})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = pool.Query(ctx, `SELECT DISTINCT key_id,model,aisystem FROM usage_events WHERE tenant=$1 AND finished_at >= $2`, tenant, since)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, model, system string
		if err = rows.Scan(&key, &model, &system); err != nil {
			return err
		}
		if s := systems[system]; s == nil {
			if key != "" {
				keys[key] = true
			}
			models[model] = true
		} else {
			s.Status.Relationships = append(s.Status.Relationships, api.AIRelationship{Kind: "Usage", Name: key, Relation: "model", Target: model})
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	inventory.Shadow.Keys = nil
	inventory.Shadow.Models = nil
	for v := range keys {
		inventory.Shadow.Keys = append(inventory.Shadow.Keys, v)
	}
	for v := range models {
		inventory.Shadow.Models = append(inventory.Shadow.Models, v)
	}
	for i := range inventory.Systems {
		relationships := inventory.Systems[i].Status.Relationships
		sort.Slice(relationships, func(i, j int) bool {
			a, b := relationships[i], relationships[j]
			return a.Kind+"/"+a.Name+"/"+a.Relation+"/"+a.Target < b.Kind+"/"+b.Name+"/"+b.Relation+"/"+b.Target
		})
	}
	sort.Strings(inventory.Shadow.Keys)
	sort.Strings(inventory.Shadow.Models)
	return nil
}
