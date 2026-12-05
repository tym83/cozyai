package enterprise

import (
	"testing"
	"time"

	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func TestAccessReviewExpandsBothScopes(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = rbac.AddToScheme(scheme)
	role := &rbac.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "reader"}, Rules: []rbac.PolicyRule{{APIGroups: []string{"ai.aenix.io"}, Resources: []string{"aisystems"}, Verbs: []string{"get"}}}}
	ref := rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "reader"}
	binding := &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "tenant-a"}, RoleRef: ref, Subjects: []rbac.Subject{{Kind: "Group", Name: "auditors"}}}
	cluster := &rbac.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "global"}, RoleRef: ref, Subjects: []rbac.Subject{{Kind: "User", Name: "risk"}}}
	other := binding.DeepCopy()
	other.Namespace = "tenant-b"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(role, binding, cluster, other).Build()
	grants, err := AccessReview(t.Context(), c, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 2 {
		t.Fatalf("%+v", grants)
	}
	if err := c.Delete(t.Context(), role); err != nil {
		t.Fatal(err)
	}
	if _, err := AccessReview(t.Context(), c, "tenant-a"); err == nil {
		t.Fatal("missing role silently skipped")
	}
}

func TestSOXPeriodIncludesOldRequestsApprovedWithinPeriod(t *testing.T) {
	scheme := runtime.NewScheme()
	gv := schema.GroupVersion{Group: "aep.aenix.io", Version: "v1alpha1"}
	scheme.AddKnownTypeWithName(gv.WithKind("ChangeRequestList"), &unstructured.UnstructuredList{})
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gv.String(), "kind": "ChangeRequest", "metadata": map[string]any{"name": "old", "namespace": "tenant-bank", "creationTimestamp": "2026-01-01T00:00:00Z"}, "spec": map[string]any{"organization": "bank", "requester": "dev", "operation": "model-promote", "target": map[string]any{"environment": "prod", "name": "model"}, "desired": map[string]any{"password": "never-export"}}, "status": map[string]any{"phase": "Applied", "approvals": []any{map[string]any{"user": "risk", "time": "2026-02-01T00:00:00Z", "decision": "approve"}}}}}
	end := obj.DeepCopy()
	end.SetName("end")
	_ = unstructured.SetNestedSlice(end.Object, []any{map[string]any{"user": "risk", "time": "2026-03-01T00:00:00Z"}}, "status", "approvals")
	nonprod := obj.DeepCopy()
	nonprod.SetName("nonprod")
	_ = unstructured.SetNestedField(nonprod.Object, "nonprod", "spec", "target", "environment")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj, end, nonprod).Build()
	from, _ := time.Parse(time.RFC3339, "2026-02-01T00:00:00Z")
	to := from.AddDate(0, 1, 0)
	out, err := ChangeEvidenceForPeriod(t.Context(), c, "bank", from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Name != "old" || len(out[0].DesiredSHA256) != 64 || out[0].Requester != "dev" {
		t.Fatalf("%+v", out)
	}
	if _, err := ChangeEvidenceForPeriod(t.Context(), c, "bank", to, from); err == nil {
		t.Fatal("reversed range accepted")
	}
}

func TestRMFMapping(t *testing.T) {
	mappings := RMF([]api.AISystem{{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: "tenant-bank"}}})
	if len(mappings) != 4 {
		t.Fatal(mappings)
	}
	for _, m := range mappings {
		if len(m.Objects) == 0 || m.GenAI == "" || m.RMF == "" {
			t.Fatal(m)
		}
	}
}
