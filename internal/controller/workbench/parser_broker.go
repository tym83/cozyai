package workbench

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workbench/worker"
	"github.com/tym83/cozyai/internal/workload"
)

type knowledgeCluster struct{ cluster *workload.Cluster }

func (r knowledgeCluster) Resolve(_ context.Context, tenant string) (*workload.Cluster, error) {
	if r.cluster == nil || r.cluster.Kind != workload.KindAppCluster || r.cluster.TenantNamespace != tenant {
		return nil, errors.New("knowledge parser requires resolved AppCluster")
	}
	return r.cluster, nil
}

func syncKnowledgeParser(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase, c worker.Config) error {
	broker := parser.Broker{Resolver: knowledgeCluster{cluster: cl}, Config: parser.Config{Tenant: k.Namespace, KnowledgeUID: string(k.UID), Image: c.ParserImage, RuntimeClass: c.RuntimeClass, EncryptedStorageClass: c.EncryptedStorageClass}, WorkerServiceAccount: knowledgeName(k) + "-ingest"}
	if err := broker.Sync(ctx, time.Now().UTC(), parser.BrokerActive); err != nil {
		return fmt.Errorf("knowledge: synchronize parser reservations: %w", err)
	}
	return nil
}

func stopKnowledgeParser(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase) (int, error) {
	// Cleanup derives only tenant/knowledge/attempt identity. Provider removal must
	// not require the revoked image, runtime or source configuration to be present.
	broker := parser.Broker{Resolver: knowledgeCluster{cluster: cl}, Config: parser.Config{Tenant: k.Namespace, KnowledgeUID: string(k.UID), Image: "cleanup@sha256:" + strings.Repeat("0", 64), RuntimeClass: "cleanup", EncryptedStorageClass: "cleanup"}, WorkerServiceAccount: knowledgeName(k) + "-ingest"}
	if err := broker.Sync(ctx, time.Now().UTC(), parser.BrokerStopping); err != nil {
		return 0, fmt.Errorf("knowledge: stop parser reservations: %w", err)
	}
	pending := 0
	for _, name := range parser.AccessRequestNames(string(k.UID)) {
		var request coordinationv1.Lease
		err := cl.Client.Get(ctx, client.ObjectKey{Namespace: k.Namespace, Name: name}, &request)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return pending, fmt.Errorf("knowledge: inspect parser cleanup: %w", err)
		}
		pending++
	}
	return pending, nil
}
