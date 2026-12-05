package parser

import (
	"context"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRequestAdmissionRejectsInvalidIdentities(t *testing.T) {
	for _, identity := range []string{"", "system:anonymous", "system:serviceaccount:" + reservationConfig().Tenant + ":ingestion"} {
		if _, _, err := RequestAdmission(reservationConfig(), "ingestion", identity); err == nil {
			t.Fatal("unsafe controller identity accepted")
		}
	}
}

// The impersonated users have cluster-admin RBAC so rejections prove admission,
// independently of the worker's narrower production Role.
func testRequestAdmission(t *testing.T, cfg *rest.Config, admin client.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := reservationConfig()
	review := &authenticationv1.SelfSubjectReview{}
	if err := admin.Create(ctx, review); err != nil {
		t.Fatal(err)
	}
	policy, binding, err := RequestAdmission(c, "ingestion", review.Status.UserInfo.Username)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	workerConfig := rest.CopyConfig(cfg)
	workerConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + c.Tenant + ":ingestion", Groups: []string{"system:masters"}}
	worker, err := client.New(workerConfig, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for policy activation using a denied controller CREATE. API status alone
	// does not prove that the admission dispatcher has observed the binding.
	if err := waitAccess(ctx, func() (bool, error) {
		request, buildErr := AccessRequest(c, 0)
		if buildErr != nil {
			return false, buildErr
		}
		createErr := admin.Create(ctx, request)
		if apierrors.IsForbidden(createErr) {
			return true, nil
		}
		if createErr != nil {
			return false, createErr
		}
		return false, admin.Delete(ctx, request)
	}); err != nil {
		t.Fatalf("activation: %v", err)
	}
	// envtest omits kube-controller-manager, which owns policy type-check status.
	// Admission compilation/enforcement below is real; only that status is supplied.
	policy.Status.ObservedGeneration = policy.Generation
	policy.Status.TypeChecking = &admissionv1.TypeChecking{}
	if err := admin.Status().Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	guard := RequestGuard{Client: admin, Config: c, WorkerServiceAccount: "ingestion"}
	if err := waitAccess(ctx, func() (bool, error) { return guard.Ensure(ctx) }); err != nil {
		t.Fatalf("guard activation: %v", err)
	}
	var observed admissionv1.ValidatingAdmissionPolicy
	if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), &observed); err != nil {
		t.Fatal(err)
	}
	if observed.Status.TypeChecking != nil && len(observed.Status.TypeChecking.ExpressionWarnings) != 0 {
		t.Fatalf("CEL warnings: %+v", observed.Status.TypeChecking.ExpressionWarnings)
	}
	for _, tt := range []struct {
		name   string
		mutate func(*coordinationv1.Lease)
	}{
		{"extra lease field", func(r *coordinationv1.Lease) { r.Spec.LeaseTransitions = new(int32(1)) }},
		{"wrong tenant", func(r *coordinationv1.Lease) { r.Namespace = "default" }},
		{"unassigned slot", func(r *coordinationv1.Lease) { r.Name = "arbitrary" }},
		{"wrong template", func(r *coordinationv1.Lease) { r.Annotations[RequestTemplateAnnotation] = "forged" }},
		{"allocation spoof", func(r *coordinationv1.Lease) { r.Annotations[NamespaceUIDAnnotation] = "forged" }},
		{"finalizer spoof", func(r *coordinationv1.Lease) { r.Finalizers = []string{RequestFinalizer} }},
		{"extended lifetime", func(r *coordinationv1.Lease) { r.Spec.LeaseDurationSeconds = new(int32(601)) }},
		{"invalid attempt", func(r *coordinationv1.Lease) { r.Spec.HolderIdentity = new("forged") }},
		{"extra metadata", func(r *coordinationv1.Lease) { r.Labels["content"] = "private" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request, err := AccessRequest(c, 0)
			if err != nil {
				t.Fatal(err)
			}
			tt.mutate(request)
			if err := worker.Create(ctx, request); !apierrors.IsForbidden(err) {
				t.Fatalf("expected admission rejection, got %v", err)
			}
		})
	}
	request, err := AccessRequest(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Create(ctx, request); err != nil {
		t.Fatalf("valid worker create: %v", err)
	}
	changed := request.DeepCopy()
	changed.Finalizers = []string{RequestFinalizer}
	if err := worker.Update(ctx, changed); !apierrors.IsForbidden(err) {
		t.Fatalf("worker update: %v", err)
	}
	if err := admin.Update(ctx, changed); err != nil {
		t.Fatalf("valid controller update: %v", err)
	}
	forged := changed.DeepCopy()
	forged.Spec.HolderIdentity = new("52ec6b65-aab7-4878-9f74-1519a9800d42")
	if err := admin.Update(ctx, forged); !apierrors.IsForbidden(err) {
		t.Fatalf("controller identity mutation: %v", err)
	}
	changed.Annotations[NamespaceUIDAnnotation] = "namespace-uid"
	if err := admin.Update(ctx, changed); err != nil {
		t.Fatalf("valid controller update: %v", err)
	}
	if err := worker.Delete(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(changed), changed); err != nil {
		t.Fatal(err)
	}
	changed.Finalizers = nil
	if err := worker.Update(ctx, changed); !apierrors.IsForbidden(err) {
		t.Fatalf("worker finalizer removal: %v", err)
	}
	if err := admin.Update(ctx, changed); err != nil {
		t.Fatalf("valid controller update: %v", err)
	}
	for range 3 {
		done, err := guard.Remove(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return
		}
	}
	t.Fatal("admission objects were not removed after reservations disappeared")
}
