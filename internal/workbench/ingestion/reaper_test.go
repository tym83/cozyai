package ingestion

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
)

type leaseProbe struct {
	active bool
	err    error
	calls  int
}

func (p *leaseProbe) AttemptActive(context.Context, string, string) (bool, error) {
	p.calls++
	return p.active, p.err
}

type guardedDelete struct {
	client.Client
	deletes int
}

func (c *guardedDelete) Delete(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	options := &client.DeleteOptions{}
	for _, opt := range opts {
		opt.ApplyToDelete(options)
	}
	if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != o.GetUID() || options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != o.GetResourceVersion() {
		return errors.New("missing deletion fence")
	}
	c.deletes++
	return c.Client.Delete(ctx, o, opts...)
}

func TestReaperOwnershipAndLiveLease(t *testing.T) {
	for _, mode := range []string{"orphan", "active", "database-error", "young", "standalone", "wrong-knowledge", "wrong-owner", "wrong-name", "invalid-attempt", "terminating", "compute-plane"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().UTC()
			attempt := uuid.NewString()
			cfg := parser.Config{Tenant: "tenant-bank", KnowledgeUID: "kb", Attempt: attempt, Image: "example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "sandbox", EncryptedStorageClass: "encrypted", Format: "md", InputSHA256: strings.Repeat("a", 64)}
			plan, err := parser.Build(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ns := plan.Namespace
			ns.UID = types.UID(uuid.NewString())
			ns.CreationTimestamp = metav1.NewTime(now.Add(-11 * time.Minute))
			ns.Annotations = map[string]string{ingestionAttemptAnnotation: "true"}
			probe := &leaseProbe{}
			switch mode {
			case "active":
				probe.active = true
			case "database-error":
				probe.err = errors.New("database unavailable")
			case "young":
				ns.CreationTimestamp = metav1.NewTime(now.Add(-9 * time.Minute))
			case "standalone":
				ns.Annotations = nil
			case "wrong-owner":
				ns.Labels[parser.OwnerLabel] = "other"
			case "wrong-name":
				ns.Name = "important-namespace"
			case "invalid-attempt":
				ns.Labels[parser.AttemptLabel] = "not-a-uuid"
			case "terminating":
				ns.DeletionTimestamp = &metav1.Time{Time: now}
				ns.Finalizers = []string{"test.example/retain"}
			}
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			cl := &guardedDelete{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()}
			cluster := &workload.Cluster{Kind: workload.KindAppCluster, TenantNamespace: cfg.Tenant, Client: cl}
			if mode == "compute-plane" {
				cluster.Kind = workload.KindComputePlane
			}
			r := Reaper{Tenant: cfg.Tenant, KnowledgeUID: cfg.KnowledgeUID, Resolver: pinnedCluster{cluster: cluster}, Leases: probe}
			if mode == "wrong-knowledge" {
				r.KnowledgeUID = "different"
			}
			count, err := r.Once(t.Context(), now)
			if mode == "database-error" || mode == "compute-plane" {
				if !errors.Is(err, ErrReaping) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			want := 0
			if mode == "orphan" {
				want = 1
			}
			if count != want || cl.deletes != want {
				t.Fatal("wrong deletion", count, cl.deletes)
			}
			if mode != "orphan" && mode != "active" && mode != "database-error" && probe.calls != 0 {
				t.Fatal("unowned namespace reached database")
			}
		})
	}
}
