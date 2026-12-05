package guardrails

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/contentlog"
)

// Auth validates callers through Kubernetes TokenReview.
type Auth struct {
	Kubernetes  kubernetes.Interface
	GatewayUser string
}

// Identity returns the authenticated token subject.
func (a Auth) Identity(r *http.Request) (string, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return "", errors.New("missing identity")
	}
	res, err := a.Kubernetes.AuthenticationV1().TokenReviews().Create(r.Context(), &authv1.TokenReview{Spec: authv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil || !res.Status.Authenticated {
		return "", errors.New("invalid identity")
	}
	return res.Status.User.Username, nil
}

// Protect requires the exact configured gateway service account.
func (a Auth) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, err := a.Identity(r)
		if err != nil || user != a.GatewayUser {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ChangeRequests reads approved AEP requests from authoritative storage.
type ChangeRequests struct{ Reader client.Reader }

// Authorize requires a time-bound request and two distinct eligible human approvers.
func (a ChangeRequests) Authorize(ctx context.Context, actor, tenant, id string) (contentlog.Grant, error) {
	deny := errors.New("approved content-log-access request required")
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "aep.aenix.io", Version: "v1alpha1", Kind: "ChangeRequest"})
	namespace, name, ok := strings.Cut(id, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
		return contentlog.Grant{}, deny
	}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		return contentlog.Grant{}, deny
	}
	get := func(path ...string) string { v, _, _ := unstructured.NestedString(obj.Object, path...); return v }
	org := get("spec", "organization")
	if org == "" || namespace != "tenant-"+org || get("spec", "desired", "namespace") != tenant || get("spec", "model") != "normal" {
		return contentlog.Grant{}, deny
	}
	if obj.GetDeletionTimestamp() != nil || get("spec", "operation") != "content-log-access" || get("spec", "requester") != actor || get("spec", "target", "kind") != "AI" {
		return contentlog.Grant{}, deny
	}
	phase := get("status", "phase")
	if phase != "Approved" && phase != "Applied" {
		return contentlog.Grant{}, deny
	}
	start, e1 := time.Parse(time.RFC3339, get("spec", "window", "start"))
	end, e2 := time.Parse(time.RFC3339, get("spec", "window", "end"))
	if e1 != nil || e2 != nil || time.Now().Before(start) || !time.Now().Before(end) || end.Sub(start) > 24*time.Hour {
		return contentlog.Grant{}, deny
	}
	if !hasContentApprovers(obj, actor, org) {
		return contentlog.Grant{}, deny
	}
	uid := get("spec", "desired", "systemUID")
	if uid == "" {
		return contentlog.Grant{}, deny
	}
	return contentlog.Grant{RequestID: id, Actor: actor, Tenant: tenant, SystemUID: uid, Expires: end}, nil
}

func hasContentApprovers(obj *unstructured.Unstructured, actor, org string) bool {
	approvals, _, _ := unstructured.NestedSlice(obj.Object, "status", "approvals")
	roles := map[string]string{}
	for _, v := range approvals {
		ap, ok := v.(map[string]any)
		if !ok {
			continue
		}
		user, _ := ap["user"].(string)
		role, _ := ap["role"].(string)
		groups, _, _ := unstructured.NestedStringSlice(ap, "groups")
		eligible := role == "security" && slices.Contains(groups, "aep-security") || role == "auditor" && slices.Contains(groups, "aep-"+org+"-auditor")
		if ap["decision"] == "reject" {
			return false
		}
		if ap["decision"] == "approve" && user != "" && user != actor && !strings.HasPrefix(user, "system:serviceaccount:") && ap["source"] != "system" && eligible {
			roles[role] = user
		}
	}
	if roles["auditor"] == "" || roles["security"] == "" || roles["auditor"] == roles["security"] {
		return false
	}
	return true
}
