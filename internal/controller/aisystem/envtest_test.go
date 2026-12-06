package aisystem

import (
	"os"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// A real remote API server verifies SSA and Job schema; no model runs locally.
func TestRemoteJobEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest runs in CI")
	}
	configureCorporateTest(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	s := scheme()
	remote, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	e := evaluation()
	e.Spec.Suite.Kind = "general"
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: e.Spec.Endpoint, Namespace: e.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: e.Spec.Revision, Digest: e.Spec.Digest, Weight: 100, Model: api.ModelReference{Name: "m"}}}}, Status: api.InferenceEndpointStatus{State: api.EndpointReady, ServiceURL: "http://revision/v1", Revisions: []api.RevisionStatus{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}}}
	management := fake.NewClientBuilder().WithScheme(s).WithObjects(e, ep).WithStatusSubresource(e).Build()
	resolver := workload.NewFake()
	resolver.Add(e.Namespace, workload.KindAppCluster, remote)
	r := &EvaluationReconciler{Client: management, Resolver: resolver, Image: "runner@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}
	if _, err = r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var jobs batchv1.JobList
	if err = remote.List(t.Context(), &jobs, client.InNamespace(e.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("%d remote jobs", len(jobs.Items))
	}
	envVars := map[string]string{}
	for _, v := range jobs.Items[0].Spec.Template.Spec.Containers[0].Env {
		envVars[v.Name] = v.Value
	}
	if envVars["SSL_CERT_FILE"] != "/etc/cozyai/corporate-ca/ca-bundle.crt" || envVars["HTTPS_PROXY"] != "http://proxy.bank.internal:3128" {
		t.Fatal(envVars)
	}
	var roots corev1.ConfigMap
	if err = remote.Get(t.Context(), client.ObjectKey{Namespace: e.Namespace, Name: "cozyai-corporate-ca"}, &roots); err != nil {
		t.Fatal(err)
	}
	var network networkingv1.NetworkPolicy
	if err = remote.Get(t.Context(), client.ObjectKey{Namespace: e.Namespace, Name: "cozyai-private-egress"}, &network); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if err = remote.List(t.Context(), &jobs, client.InNamespace(e.Namespace)); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("idempotency: %v jobs=%d", err, len(jobs.Items))
	}
}
