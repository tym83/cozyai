package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ingestionAttemptAnnotation = "ai.aenix.io/durable-ingestion-attempt"
const OrphanAge = 10 * time.Minute

var ErrReaping = errors.New("parser orphan cleanup failed")

// AttemptActive uses database time and includes superseded generations: changing
// a source revision must not allow cleanup while the prior lease is still live.
func (q Queue) AttemptActive(ctx context.Context, knowledge, attempt string) (bool, error) {
	if !q.valid(Key{knowledge, "reaper", "attempt"}, "check") {
		return false, ErrReaping
	}
	if _, err := uuid.Parse(attempt); err != nil {
		return false, ErrReaping
	}
	var active bool
	err := q.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workbench_ingestion WHERE tenant=$1 AND knowledge_uid=$2 AND attempt::text=$3 AND lease_until>clock_timestamp())`, q.Tenant, knowledge, attempt).Scan(&active)
	return active, err
}

type AttemptLeases interface {
	AttemptActive(context.Context, string, string) (bool, error)
}
type Reaper struct {
	Tenant, KnowledgeUID string
	Resolver             workload.ClusterResolver
	Leases               AttemptLeases
}

// Once requests deletion of at most 100 expired private staging namespaces.
// It does not remove finalizers or claim that retained storage was cryptoshredded.
// Database/API errors fail closed; standalone parser-plan/e2e namespaces are excluded.
func (r Reaper) Once(ctx context.Context, now time.Time) (int, error) {
	if r.Tenant == "" || r.KnowledgeUID == "" || r.Resolver == nil || r.Leases == nil || now.IsZero() {
		return 0, ErrReaping
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cluster, err := r.Resolver.Resolve(ctx, r.Tenant)
	if err != nil || cluster == nil || cluster.Kind != workload.KindAppCluster || cluster.TenantNamespace != r.Tenant || cluster.Client == nil {
		return 0, ErrReaping
	}
	count := 0
	cursor := ""
	// Bound API work even if the organization has accumulated many namespaces.
	for range 100 {
		var list corev1.NamespaceList
		if err = cluster.Client.List(ctx, &list, client.MatchingLabels{api.LabelTenant: r.Tenant, api.LabelManaged: "true"}, client.Limit(100), client.Continue(cursor)); err != nil {
			return count, ErrReaping
		}
		for _, ns := range list.Items {
			attempt := ns.Labels[parser.AttemptLabel]
			if ns.Annotations[ingestionAttemptAnnotation] != "true" || ns.CreationTimestamp.IsZero() || now.Sub(ns.CreationTimestamp.Time) < OrphanAge || !ns.DeletionTimestamp.IsZero() {
				continue
			}
			if _, err = uuid.Parse(attempt); err != nil {
				continue
			}
			sum := sha256.Sum256([]byte(r.Tenant + "\x00" + r.KnowledgeUID + "\x00" + attempt))
			owner := hex.EncodeToString(sum[:16])
			if ns.Name != "wbparse-"+owner || ns.Labels[parser.OwnerLabel] != owner || ns.UID == "" || ns.ResourceVersion == "" {
				continue
			}
			active, e := r.Leases.AttemptActive(ctx, r.KnowledgeUID, attempt)
			if e != nil {
				return count, ErrReaping
			}
			if active {
				continue
			}
			if err = cluster.Client.Delete(ctx, &ns, client.Preconditions{UID: &ns.UID, ResourceVersion: &ns.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
				return count, ErrReaping
			}
			count++
			if count == 100 {
				return count, nil
			}
		}
		cursor = list.Continue
		if cursor == "" {
			return count, nil
		}
	}
	return count, nil
}
