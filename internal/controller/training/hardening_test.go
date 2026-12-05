package training

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/controller/core"
)

func TestTrainingCorporatePolicy(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COZYAI_WORKLOAD_CA_FILE", bundle)
	t.Setenv("COZYAI_WORKLOAD_HTTPS_PROXY", "http://proxy.bank.internal:3128")
	t.Setenv("COZYAI_PRIVATE_ONLY", "true")
	t.Setenv("COZYAI_INTERNAL_INGRESS_CLASS", "bank-internal")
	r, remote, _, j := setup(t)
	reconcile(t, r, j)
	rt := core.Object(runtimeGVK, j.Namespace, Name(j))
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(rt), rt); err != nil {
		t.Fatal(err)
	}
	jobs, _, _ := unstructured.NestedSlice(rt.Object, "spec", "template", "spec", "replicatedJobs")
	job := jobs[0].(map[string]any)
	pod, _, _ := unstructured.NestedMap(job, "template", "spec", "template", "spec")
	var spec corev1.PodSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(pod, &spec); err != nil {
		t.Fatal(err)
	}
	c := spec.Containers[0]
	env := map[string]string{}
	for _, v := range c.Env {
		env[v.Name] = v.Value
	}
	if env["HTTPS_PROXY"] != "http://proxy.bank.internal:3128" || env["SSL_CERT_FILE"] != "/etc/cozyai/corporate-ca/ca-bundle.crt" {
		t.Fatal(env)
	}
	if c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("writable rootfs")
	}
	var ca corev1.ConfigMap
	if err := remote.Get(t.Context(), client.ObjectKey{Namespace: j.Namespace, Name: "cozyai-corporate-ca"}, &ca); err != nil {
		t.Fatal(err)
	}
	// A second additive policy must never open public object-store egress.
	r.Options.ModelBucketCIDRs = []string{"0.0.0.0/0"}
	policy, err := NetworkPolicy(j, j.Namespace, r.Options)
	if err != nil {
		t.Fatal(err)
	}
	if err = core.Apply(t.Context(), remote, policy); err == nil || !strings.Contains(err.Error(), "non-private") {
		t.Fatalf("public egress accepted: %v", err)
	}
}
