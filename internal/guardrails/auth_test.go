package guardrails

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestInternalCallerMustBeExactGateway(t *testing.T) {
	for _, name := range []string{"system:serviceaccount:cozy-ai:cozyai-gateway", "system:serviceaccount:other:cozyai-gateway", "user"} {
		kube := kubefake.NewClientset()
		kube.PrependReactor("create", "tokenreviews", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, &authv1.TokenReview{Status: authv1.TokenReviewStatus{Authenticated: true, User: authv1.UserInfo{Username: name}}}, nil
		})
		a := Auth{Kubernetes: kube, GatewayUser: "system:serviceaccount:cozy-ai:cozyai-gateway"}
		called := false
		handler := a.Protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/guardrails/v1/check", nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if called != (name == a.GatewayUser) {
			t.Fatal("identity escaped gateway boundary", name, w.Code)
		}
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/guardrails/v1/check", nil))
		if w.Code != 403 {
			t.Fatal("anonymous allowed")
		}
	}
}

func approvedRequest() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ChangeRequest",
		"metadata": map[string]any{"name": "read", "namespace": "tenant-bank"},
		"spec":     map[string]any{"organization": "bank", "operation": "content-log-access", "model": "normal", "requester": "reader", "target": map[string]any{"kind": "AI"}, "desired": map[string]any{"namespace": "tenant-bank-prod", "systemUID": "system-uid"}, "window": map[string]any{"start": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), "end": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}},
		"status": map[string]any{"phase": "Approved", "approvals": []any{
			map[string]any{"user": "auditor", "role": "auditor", "groups": []any{"aep-bank-auditor"}, "decision": "approve", "source": "portal"},
			map[string]any{"user": "security", "role": "security", "groups": []any{"aep-security"}, "decision": "approve", "source": "portal"},
		}},
	}}
}

func TestApprovedContentAccessBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mutate        func(*unstructured.Unstructured)
		actor, tenant string
		allowed       bool
	}{
		{"valid", nil, "reader", "tenant-bank-prod", true},
		{"wrong actor", nil, "intruder", "tenant-bank-prod", false},
		{"wrong tenant", nil, "reader", "tenant-other-prod", false},
		{"expired", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, time.Now().Add(-time.Second).Format(time.RFC3339), "spec", "window", "end")
		}, "reader", "tenant-bank-prod", false},
		{"pending", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Pending", "status", "phase")
		}, "reader", "tenant-bank-prod", false},
		{"same approver", func(u *unstructured.Unstructured) {
			v, _, _ := unstructured.NestedSlice(u.Object, "status", "approvals")
			v[0].(map[string]any)["user"] = "security"
			_ = unstructured.SetNestedSlice(u.Object, v, "status", "approvals")
		}, "reader", "tenant-bank-prod", false},
		{"self approval", func(u *unstructured.Unstructured) {
			v, _, _ := unstructured.NestedSlice(u.Object, "status", "approvals")
			v[0].(map[string]any)["user"] = "reader"
			_ = unstructured.SetNestedSlice(u.Object, v, "status", "approvals")
		}, "reader", "tenant-bank-prod", false},
		{"forged role", func(u *unstructured.Unstructured) {
			v, _, _ := unstructured.NestedSlice(u.Object, "status", "approvals")
			v[0].(map[string]any)["groups"] = []any{"aep-other-auditor"}
			_ = unstructured.SetNestedSlice(u.Object, v, "status", "approvals")
		}, "reader", "tenant-bank-prod", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := approvedRequest()
			if tc.mutate != nil {
				tc.mutate(u)
			}
			s := runtime.NewScheme()
			s.AddKnownTypeWithName(schema.GroupVersionKind{Group: "aep.aenix.io", Version: "v1alpha1", Kind: "ChangeRequest"}, &unstructured.Unstructured{})
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(u).Build()
			a := ChangeRequests{Reader: cl}
			grant, err := a.Authorize(t.Context(), tc.actor, tc.tenant, "tenant-bank/read")
			if (err == nil) != tc.allowed {
				t.Fatalf("grant=%+v err=%v", grant, err)
			}
		})
	}
}
