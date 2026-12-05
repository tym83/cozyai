package orgpolicy

import (
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	ai "github.com/tym83/cozyai/api/v1alpha1"
)

func TestRealAPISingletonAndAcknowledgement(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest runs in CI")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := "tenant-acme-prod"
	if err := cl.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	p := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: ns}, Spec: ai.AIOrganizationPolicySpec{AllowedModels: ai.OrganizationModels{}, ModelRequirements: ai.OrganizationModelRequirements{MaxRiskClass: "limited"}, ContentLogging: "off"}}
	if err := cl.Create(t.Context(), p); !apierrors.IsInvalid(err) {
		t.Fatalf("non-singleton: %v", err)
	}
	p.Name = "default"
	if err := cl.Create(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	e := &Evaluator{Reader: cl}
	if err := e.Acknowledge(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal(err)
	}
	if p.Status.ObservedGeneration != p.Generation {
		t.Fatal(p.Status)
	}
	stale := p.DeepCopy()
	p.Spec.ModelRequirements.RequireSigned = true
	if err := cl.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if p.Status.ObservedGeneration == p.Generation {
		t.Fatal("new generation incorrectly acknowledged")
	}
	if err := cl.Status().Update(t.Context(), stale); !apierrors.IsConflict(err) {
		t.Fatalf("stale acknowledgement: %v", err)
	}
}
