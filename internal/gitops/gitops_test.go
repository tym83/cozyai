package gitops

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func stored() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "GPUPod", "metadata": map[string]any{"name": "pod", "namespace": "tenant", "uid": "123", "resourceVersion": "42", "finalizers": []any{"meter"}, "annotations": map[string]any{api.AnnotationManagedBy: api.ManagedByGitOps, api.AnnotationUsageSuspended: "Suspended", "kubectl.kubernetes.io/last-applied-configuration": "secret"}}, "spec": map[string]any{"image": "example@sha256:abc"}, "status": map[string]any{"phase": "Ready"}}}
}
func TestManifest(t *testing.T) {
	o := stored()
	m, err := Manifest(o)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m.Object)
	for _, s := range []string{"status", "uid", "resourceVersion", "finalizers", "last-applied", "usage-suspended"} {
		if strings.Contains(string(b), s) {
			t.Fatalf("runtime field survived: %s", b)
		}
	}
	if m.GetName() != o.GetName() || m.GetAnnotations()[api.AnnotationManagedBy] != api.ManagedByGitOps {
		t.Fatal("lost declarative metadata")
	}
	if o.GetUID() == "" || o.Object["status"] == nil {
		t.Fatal("mutated original")
	}
	o.SetAPIVersion("v1")
	o.SetKind("Secret")
	if _, err := Manifest(o); err == nil {
		t.Fatal("exported Secret")
	}
}
func TestConflict(t *testing.T) {
	err := CheckWrite(stored(), "GPUPod")
	if err == nil {
		t.Fatal("write allowed")
	}
	w := httptest.NewRecorder()
	WriteConflict(w, err.(*Conflict))
	if w.Code != 409 || !strings.Contains(w.Body.String(), `"code":"managed_by_gitops"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	o := stored()
	o.SetAnnotations(nil)
	if err := CheckWrite(o, "GPUPod"); err != nil {
		t.Fatal(err)
	}
}
func TestValidator(t *testing.T) {
	old, _ := json.Marshal(stored().Object)
	v := Validator{TrustedUsers: map[string]bool{"system:serviceaccount:flux-system:kustomize-controller": true}}
	for _, tc := range []struct {
		name, user, sub string
		op              admissionv1.Operation
		raw             []byte
		allowed         bool
		code            int32
	}{
		{"remove annotation", "alice", "", admissionv1.Update, old, false, 409},
		{"delete", "alice", "", admissionv1.Delete, old, false, 409},
		{"status is not bypass", "alice", "status", admissionv1.Update, old, false, 409},
		{"git reconciler", "system:serviceaccount:flux-system:kustomize-controller", "", admissionv1.Update, old, true, 200},
		{"arbitrary service account", "system:serviceaccount:tenant:default", "", admissionv1.Update, old, false, 409},
		{"missing old object", "alice", "", admissionv1.Update, nil, false, 400},
		{"create", "alice", "", admissionv1.Create, nil, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Resource: metav1.GroupVersionResource{Group: "ai.aenix.io", Resource: "gpupods"}, Kind: metav1.GroupVersionKind{Kind: "GPUPod"}, Operation: tc.op, UserInfo: authv1.UserInfo{Username: tc.user}, SubResource: tc.sub, OldObject: runtime.RawExtension{Raw: tc.raw}, Object: runtime.RawExtension{Raw: []byte(`{"metadata":{"annotations":{}}}`)}}}
			resp := v.Handle(context.Background(), req)
			if resp.Allowed != tc.allowed || resp.Result.Code != tc.code {
				t.Fatalf("%+v", resp)
			}
		})
	}
}
