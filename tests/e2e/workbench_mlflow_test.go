package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/registry"
)

func mlflowEvidenceFixture(t *testing.T) (mlflowFixture, registry.Version, *api.Model, *api.ModelApproval, *unstructured.Unstructured, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	f := mlflowFixture{Organization: "workbench-e2e-bank", Tier: "nonprod", RegisteredModel: "workbench-e2e-model", Version: "1", Model: "workbench-e2e-candidate", Phase: "approved", Requester: "developer"}
	var version registry.Version
	data := `{"name":"workbench-e2e-model","version":"1","run_id":"fixture-run","status":"READY","tags":[{"key":"cozyai.oci","value":"registry.example/fixture@sha256:` + strings.Repeat("a", 64) + `"},{"key":"cozyai.format","value":"safetensors"}]}`
	if err := json.Unmarshal([]byte(data), &version); err != nil {
		t.Fatal(err)
	}
	model, err := registry.Candidate(version, "tenant-"+f.Organization+"-"+f.Tier, f.Model)
	if err != nil {
		t.Fatal(err)
	}
	model.UID = "fixture-model"
	model.Generation = 1
	model.Status = api.ModelStatus{ObservedGeneration: 1, Phase: api.ModelReady, Digest: "sha256:" + strings.Repeat("b", 64), SignedBy: "fixture-signer", AIBOMURI: "s3://fixture/bom", Scan: &api.ModelScan{Result: "Passed"}, ApprovedBy: "fixture-approval"}
	approval := &api.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "fixture-approval", Namespace: model.Namespace, UID: "fixture-approval-uid", CreationTimestamp: metav1.NewTime(now.Add(-time.Second))}, Spec: api.ModelApprovalSpec{Model: api.ModelReference{Kind: "Model", Name: model.Name}, Digest: model.Status.Digest, ApprovedBy: "validator", ChangeRequest: "fixture-change"}, Status: api.ModelApprovalStatus{Valid: true}}
	change := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ChangeRequest",
		"metadata": map[string]any{"name": "fixture-change", "namespace": "tenant-" + f.Organization, "uid": "fixture-change-uid", "creationTimestamp": now.Add(-time.Minute).Format(time.RFC3339Nano)},
		"spec":     map[string]any{"organization": f.Organization, "operation": "model-approve", "requester": f.Requester, "target": map[string]any{"kind": "AI", "name": model.Name, "environment": f.Tier}, "desired": map[string]any{"digest": model.Status.Digest, "trustRemoteCode": false}},
		"status":   map[string]any{"phase": "Applied", "approvals": []any{map[string]any{"user": "validator", "time": now.Add(-30 * time.Second).Format(time.RFC3339Nano)}}},
	}}
	return f, version, model, approval, change, now
}

func TestMLflowEvidenceRejectsUnsafeAndStaleApprovals(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*api.Model, *api.ModelApproval, *unstructured.Unstructured)
	}{
		{"valid", func(*api.Model, *api.ModelApproval, *unstructured.Unstructured) {}},
		{"digest", func(_ *api.Model, a *api.ModelApproval, _ *unstructured.Unstructured) {
			a.Spec.Digest = "sha256:" + strings.Repeat("c", 64)
		}},
		{"self", func(_ *api.Model, a *api.ModelApproval, _ *unstructured.Unstructured) {
			a.Spec.ApprovedBy = "developer"
		}},
		{"expired", func(_ *api.Model, a *api.ModelApproval, _ *unstructured.Unstructured) {
			a.Spec.ExpiresAt = &metav1.Time{Time: time.Unix(0, 0)}
		}},
		{"generation", func(m *api.Model, _ *api.ModelApproval, _ *unstructured.Unstructured) { m.Generation++ }},
		{"unsigned", func(m *api.Model, _ *api.ModelApproval, _ *unstructured.Unstructured) { m.Status.SignedBy = "" }},
		{"unsafe-scan", func(m *api.Model, _ *api.ModelApproval, _ *unstructured.Unstructured) {
			m.Status.Scan.HasExecutableCode = true
		}},
		{"missing-bom", func(m *api.Model, _ *api.ModelApproval, _ *unstructured.Unstructured) { m.Status.AIBOMURI = "" }},
		{"wrong-provenance", func(m *api.Model, _ *api.ModelApproval, _ *unstructured.Unstructured) {
			m.Annotations["ai.aenix.io/mlflow-version"] = "2"
		}},
		{"unapplied", func(_ *api.Model, _ *api.ModelApproval, c *unstructured.Unstructured) {
			c.Object["status"] = map[string]any{"phase": "Pending"}
		}},
		{"wrong-change", func(_ *api.Model, _ *api.ModelApproval, c *unstructured.Unstructured) {
			c.Object["spec"] = map[string]any{"operation": "model-promote"}
		}},
		{"future-approval", func(_ *api.Model, _ *api.ModelApproval, c *unstructured.Unstructured) {
			c.Object["status"] = map[string]any{"phase": "Applied", "approvals": []any{map[string]any{"user": "validator", "time": time.Now().Add(time.Hour).Format(time.RFC3339Nano)}}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, v, m, a, c, now := mlflowEvidenceFixture(t)
			tt.mutate(m, a, c)
			reader := mlflowEvidenceReader(t, m, a, c)
			err := verifyMLflowFixture(t.Context(), reader, f, v, now)
			if (err == nil) != (tt.name == "valid") {
				t.Fatalf("unexpected evidence result: %v", err)
			}
		})
	}
}

func TestMLflowDraftHasNoApprovalAuthority(t *testing.T) {
	f, v, m, a, c, now := mlflowEvidenceFixture(t)
	f.Phase = "draft"
	m.Status.ApprovedBy = ""
	if err := verifyMLflowFixture(t.Context(), mlflowEvidenceReader(t, m), f, v, now); err != nil {
		t.Fatal(err)
	}
	if err := verifyMLflowFixture(t.Context(), mlflowEvidenceReader(t, m, a, c), f, v, now); err == nil {
		t.Fatal("draft accepted an approval")
	}
	f.Organization = "production"
	if err := verifyMLflowFixture(t.Context(), mlflowEvidenceReader(t, m), f, v, now); err == nil {
		t.Fatal("non-fixture organization accepted")
	}
}

func mlflowEvidenceReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		t.Fatal("evidence driver attempted mutation")
		return nil
	}}).Build()
}

func TestMLflowFixtureInputBounds(t *testing.T) {
	f, _, _, _, _, _ := mlflowEvidenceFixture(t)
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture.json")
	for _, payload := range [][]byte{append(append([]byte{}, data...), []byte(` {}`)...), []byte(`{"unknown":true}`), append(append([]byte{}, data...), []byte(strings.Repeat(" ", 65537))...)} {
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readMLflowFixture(path); err == nil {
			t.Fatal("invalid fixture accepted")
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMLflowFixture(path); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "first\nsecond", strings.Repeat("x", 8193)} {
		if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readMLflowToken(path); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
}
