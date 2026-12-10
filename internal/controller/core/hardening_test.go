package core

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestApplyCorporateBundleBeforeWorkload(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ts.Close()
	file := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COZYAI_WORKLOAD_CA_FILE", file)
	t.Setenv("COZYAI_WORKLOAD_HTTPS_PROXY", "http://proxy.internal:3128")
	c := fake.NewClientBuilder().WithScheme(scheme(t)).Build()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "tenant"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example"}}}}
	if err := Apply(t.Context(), c, p); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "tenant", Name: "cozyai-corporate-ca"}, &cm); err != nil || cm.Data["ca-bundle.crt"] == "" {
		t.Fatal(err)
	}
	var got corev1.Pod
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(p), &got); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range got.Spec.Containers[0].Env {
		found = found || e.Name == "SSL_CERT_FILE"
	}
	if !found || len(got.Spec.Volumes) != 1 {
		t.Fatal("missing projection", got.Spec)
	}
	if len(p.Spec.Containers[0].Env) != 0 {
		t.Fatal("input object was mutated")
	}
	if err := os.WriteFile(file, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.Name = "invalid"
	if err := Apply(t.Context(), c, p); err == nil {
		t.Fatal("invalid bundle accepted")
	}
}
