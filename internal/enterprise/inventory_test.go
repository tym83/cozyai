package enterprise

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	api "github.com/tym83/cozyai/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func TestDiscoveryAndExports(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	for _, kind := range []string{"RAGCollection", "Dataset", "FineTune"} {
		scheme.AddKnownTypeWithName(api.GroupVersion.WithKind(kind+"List"), &unstructured.UnstructuredList{})
	}
	ns := "tenant-bank-prod"
	system := &api.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: ns}, Spec: api.AISystemSpec{Owner: "=formula", Purpose: "Credit, risk", Role: "deployer", RiskClass: "high", FRIA: "https://example/fria"}}
	key := &api.APIKey{ObjectMeta: metav1.ObjectMeta{Name: "caller", Namespace: ns}, Spec: api.APIKeySpec{AISystem: "credit", Owner: api.APIKeyOwner{Kind: "service", Name: "risk"}, AllowedModels: []string{"published"}}}
	shadow := key.DeepCopy()
	shadow.Name = "shadow"
	shadow.Spec.AISystem = "missing"
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "ep", Namespace: ns}, Spec: api.InferenceEndpointSpec{Publish: &api.Publish{Name: "published"}, Revisions: []api.EndpointRevision{{Model: api.ModelReference{Kind: "Model", Name: "m"}}}}}
	model := &api.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: ns}}
	orphan := model.DeepCopy()
	orphan.Name = "orphan"
	foreign := shadow.DeepCopy()
	foreign.Name = "foreign"
	foreign.Namespace = "tenant-other-prod"
	dataset := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.GroupVersion.String(), "kind": "Dataset", "metadata": map[string]any{"name": "training", "namespace": ns, "labels": map[string]any{api.LabelAISystem: "credit"}}, "spec": map[string]any{"sources": []any{"s3://docs/v1"}}}}
	finetune := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.GroupVersion.String(), "kind": "FineTune", "metadata": map[string]any{"name": "tune", "namespace": ns, "labels": map[string]any{api.LabelAISystem: "credit"}}, "spec": map[string]any{"baseModel": "m", "dataset": "training", "outputModel": "tuned"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, key, shadow, ep, model, orphan, foreign, dataset, finetune).Build()
	inv, err := Discover(t.Context(), c, ns)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Shadow.Keys) != 1 || inv.Shadow.Keys[0] != "shadow" || len(inv.Shadow.Models) != 1 || inv.Shadow.Models[0] != "orphan" {
		t.Fatalf("%+v", inv.Shadow)
	}
	if len(inv.Systems[0].Status.Relationships) != 7 {
		t.Fatalf("%+v", inv.Systems[0].Status)
	}
	var b bytes.Buffer
	if err = BankCSV(&b, inv.Systems); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&b).ReadAll()
	if err != nil || rows[1][2] != "'=formula" || rows[1][3] != "Credit, risk" {
		t.Fatalf("%v %v", rows, err)
	}
	if err = EUExport(&b, inv.Systems); err != nil {
		t.Fatal(err)
	}
	var records []EURecord
	if err = json.Unmarshal(b.Bytes(), &records); err != nil {
		t.Fatal(err)
	}
	if records[0].FRIA != system.Spec.FRIA {
		t.Fatal("missing FRIA")
	}
	if strings.Contains(b.String(), "api_key") {
		t.Fatal("key material exported")
	}
}
