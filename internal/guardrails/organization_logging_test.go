package guardrails

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
)

type modeStore struct{ mode string }

func (s *modeStore) Write(_ context.Context, system contentlog.System, _, _ string, _ []byte) error {
	s.mode = system.Mode
	return nil
}

func TestOrganizationOverridesSystemLogging(t *testing.T) {
	for _, mode := range []string{"off", "hashed", "encrypted-full"} {
		t.Run(mode, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = ai.AddToScheme(scheme)
			system := &ai.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "tenant-a", UID: "uid", Finalizers: []string{ContentFinalizer}}, Spec: ai.AISystemSpec{ContentLogging: "encrypted-full", RiskClass: "limited"}}
			org := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"}, Spec: ai.AIOrganizationPolicySpec{ContentLogging: mode}}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, org).Build()
			store := &modeStore{}
			recorder := ContentRecorder{Client: cl, Store: store}
			err := recorder.Record(t.Context(), Request{Tenant: "tenant-a", Phase: "pre", Body: json.RawMessage(`{}`)}, ai.AIGuardrails{Spec: ai.AIGuardrailsSpec{AISystem: "app"}}, "allow")
			if err != nil || store.mode != mode {
				t.Fatalf("%s %v", store.mode, err)
			}
		})
	}
}

func TestOrganizationSnapshotDoesNotMixGenerations(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	system := &ai.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "tenant-a", UID: "system", Finalizers: []string{ContentFinalizer}}, Spec: ai.AISystemSpec{ContentLogging: "off", RiskClass: "limited"}}
	guard := &ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "bank", Namespace: "tenant-a"}, Spec: ai.AIGuardrailsSpec{AISystem: "app", Tier: "nonprod"}}
	org := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a", UID: "org", Generation: 1}, Spec: ai.AIOrganizationPolicySpec{Guardrails: &ai.OrganizationGuardrails{Policy: "bank", FailMode: "closed"}, ContentLogging: "encrypted-full"}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, guard, org).Build()
	store := &modeStore{}
	svc := &Service{Policies: KubernetesPolicies{Reader: cl}, Recorder: ContentRecorder{Client: cl, Store: store}, Inspector: inspectorFunc(func(ctx context.Context, _ Request, _ ai.AIGuardrailsSpec) (Decision, error) {
		org.Generation = 2
		org.Spec.ContentLogging = "off"
		org.Spec.Guardrails.FailMode = "open"
		if err := cl.Update(ctx, org); err != nil {
			t.Fatal(err)
		}
		return Decision{}, errors.New("worker offline")
	})}
	if _, err := svc.Check(t.Context(), Request{Tenant: "tenant-a", Model: "model", Phase: "pre", Body: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("in-flight failure policy changed")
	}
	if store.mode != "encrypted-full" {
		t.Fatalf("logging generation changed during request: %s", store.mode)
	}
	d, err := svc.Check(t.Context(), Request{Tenant: "tenant-a", Model: "model", Phase: "pre", Body: json.RawMessage(`{}`)})
	if err != nil || d.Action != "allow" || d.PolicyGeneration != 2 || store.mode != "off" {
		t.Fatalf("next request did not load generation 2: %+v %s %v", d, store.mode, err)
	}
}
