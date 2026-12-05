package aisystem

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/managedfields"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func configureCorporateTest(t *testing.T) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	bundle := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COZYAI_WORKLOAD_CA_FILE", bundle)
	t.Setenv("COZYAI_WORKLOAD_HTTPS_PROXY", "http://proxy.bank.internal:3128")
	t.Setenv("COZYAI_PRIVATE_ONLY", "true")
	t.Setenv("COZYAI_INTERNAL_INGRESS_CLASS", "bank-internal")
}

func TestEvaluationAppliesCorporatePolicy(t *testing.T) {
	configureCorporateTest(t)
	for _, engine := range []string{"", "garak", "pyrit"} {
		s := scheme()
		if err := clientgoscheme.AddToScheme(s); err != nil {
			t.Fatal(err)
		}
		// The fake still adds NetworkPolicy.status, removed from the v0.37 schema.
		// Envtest covers API schema validation; this test checks policy projection.
		c := fake.NewClientBuilder().WithScheme(s).WithTypeConverters(managedfields.NewDeducedTypeConverter()).Build()
		e := evaluation()
		e.Name = "eval-" + engine
		if engine != "" {
			e.Spec.Suite.Kind = "safety"
			e.Spec.Suite.Engine = engine
		}
		job, err := BuildJob(e, "runner@sha256:abc", "http://revision/v1", "model")
		if err != nil {
			t.Fatal(err)
		}
		if err = apply(t.Context(), c, job); err != nil {
			t.Fatal(err)
		}
		var got batchv1.Job
		if err = c.Get(t.Context(), client.ObjectKeyFromObject(job), &got); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{}
		for _, v := range got.Spec.Template.Spec.Containers[0].Env {
			env[v.Name] = v.Value
		}
		if env["HTTPS_PROXY"] != "http://proxy.bank.internal:3128" || env["SSL_CERT_FILE"] != "/etc/cozyai/corporate-ca/ca-bundle.crt" {
			t.Fatal(env)
		}
		var cm corev1.ConfigMap
		if err = c.Get(t.Context(), client.ObjectKey{Namespace: job.Namespace, Name: "cozyai-corporate-ca"}, &cm); err != nil {
			t.Fatal(err)
		}
		var policy networkingv1.NetworkPolicy
		if err = c.Get(t.Context(), client.ObjectKey{Namespace: job.Namespace, Name: "cozyai-private-egress"}, &policy); err != nil {
			t.Fatal(err)
		}
		if len(policy.Spec.Egress) != 1 {
			t.Fatal("unexpected public egress", policy.Spec)
		}
	}
}
