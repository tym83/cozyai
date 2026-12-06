package parser

import (
	"context"
	"errors"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestRequestGuardReadiness(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		change                 func(*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding)
		identity               string
		active, ready, wantErr bool
	}{
		{name: "active", identity: "controller", active: true, ready: true},
		{name: "binding not propagated", identity: "controller"},
		{name: "identity unavailable", active: true, wantErr: true},
		{name: "stale status", identity: "controller", active: true, change: func(p *admissionv1.ValidatingAdmissionPolicy, _ *admissionv1.ValidatingAdmissionPolicyBinding) {
			p.Status.ObservedGeneration = 1
		}},
		{name: "unchecked", identity: "controller", active: true, change: func(p *admissionv1.ValidatingAdmissionPolicy, _ *admissionv1.ValidatingAdmissionPolicyBinding) {
			p.Status.TypeChecking = nil
		}},
		{name: "CEL warning", identity: "controller", active: true, change: func(p *admissionv1.ValidatingAdmissionPolicy, _ *admissionv1.ValidatingAdmissionPolicyBinding) {
			p.Status.TypeChecking.ExpressionWarnings = []admissionv1.ExpressionWarning{{FieldRef: "spec.validations[0].expression", Warning: "invalid"}}
		}},
		{name: "foreign policy", identity: "controller", active: true, wantErr: true, change: func(p *admissionv1.ValidatingAdmissionPolicy, _ *admissionv1.ValidatingAdmissionPolicyBinding) {
			p.Labels[KnowledgeUIDLabel] = "foreign"
		}},
		{name: "foreign binding", identity: "controller", active: true, wantErr: true, change: func(_ *admissionv1.ValidatingAdmissionPolicy, b *admissionv1.ValidatingAdmissionPolicyBinding) {
			b.Labels[KnowledgeUIDLabel] = "foreign"
		}},
		{name: "policy drift", identity: "controller", active: true, change: func(p *admissionv1.ValidatingAdmissionPolicy, _ *admissionv1.ValidatingAdmissionPolicyBinding) {
			p.Spec.FailurePolicy = new(admissionv1.Ignore)
		}},
		{name: "binding drift", identity: "controller", active: true, change: func(_ *admissionv1.ValidatingAdmissionPolicy, b *admissionv1.ValidatingAdmissionPolicyBinding) {
			b.Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Warn}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := reservationConfig()
			p, b, err := RequestAdmission(c, "ingestion", "controller")
			if err != nil {
				t.Fatal(err)
			}
			p.Generation = 7
			p.Status = admissionv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 7, TypeChecking: &admissionv1.TypeChecking{}}
			if tc.change != nil {
				tc.change(p, b)
			}
			cl := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(p, b).WithStatusSubresource(p).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if review, ok := object.(*authenticationv1.SelfSubjectReview); ok {
					review.Status.UserInfo.Username = tc.identity
					return nil
				}
				if _, ok := object.(*coordinationv1.Lease); ok {
					options := &client.CreateOptions{}
					for _, opt := range opts {
						opt.ApplyToCreate(options)
					}
					if len(options.DryRun) != 1 || options.DryRun[0] != "All" {
						t.Fatal("activation probe was not a dry run")
					}
					if tc.active {
						return apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, object.GetName(), errors.New("ValidatingAdmissionPolicy '"+p.Name+"' denied request: parser request mutation is not authorized"))
					}
					return nil
				}
				return cl.Create(ctx, object, opts...)
			}}).Build()
			ready, err := (RequestGuard{Client: cl, Config: c, WorkerServiceAccount: "ingestion"}).Ensure(t.Context())
			if ready != tc.ready || (err != nil) != tc.wantErr {
				t.Fatalf("ready=%t error=%v", ready, err)
			}
		})
	}
}

func TestRequestGuardCleanupPreservesOutstandingRequests(t *testing.T) {
	c := reservationConfig()
	p, b, err := RequestAdmission(c, "ingestion", "controller")
	if err != nil {
		t.Fatal(err)
	}
	request, err := AccessRequest(c, 0)
	if err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(p, b, request).Build()
	guard := RequestGuard{Client: cl, Config: c, WorkerServiceAccount: "ingestion"}
	if done, err := guard.Remove(t.Context()); err != nil || done {
		t.Fatalf("pending reservation cleanup: done=%t err=%v", done, err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(b), b); err != nil {
		t.Fatal("binding removed before cleanup", err)
	}
	if err := cl.Delete(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	b.Labels[KnowledgeUIDLabel] = "foreign"
	if err := cl.Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if done, err := guard.Remove(t.Context()); err == nil || done {
		t.Fatal("foreign admission binding removed")
	}
}
