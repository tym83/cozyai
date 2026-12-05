package organizationapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/storetest"
)

type auth struct{ u identity.User }

func (a auth) Authenticate(context.Context, string) (identity.User, error) { return a.u, nil }
func TestTenantRoleMatrix(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&ai.Model{ObjectMeta: metav1.ObjectMeta{Name: "own-model", Namespace: "tenant-acme-prod"}}, &ai.Model{ObjectMeta: metav1.ObjectMeta{Name: "foreign-model", Namespace: "tenant-other-prod"}}).Build()
	for _, role := range []string{"developer", "platform", "approver", "auditor", "finance", "security", "admin"} {
		for _, resource := range []string{"models", "endpoints", "keys", "systems", "evaluations"} {
			for _, org := range []string{"acme", "other"} {
				t.Run(role+"/"+resource+"/"+org, func(t *testing.T) {
					s := &Server{Reader: cl, Auth: auth{identity.User{Subject: "alice", Groups: []string{"/aep-acme-" + role}}}, Keys: storetest.NewAPIKeys()}
					req := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/organizations/"+org+"/ai/"+resource+"?tier=prod", nil)
					req.Header.Set("Authorization", "Bearer signed-user-token")
					req.Header.Set("X-Tenant", "tenant-other-prod")
					w := httptest.NewRecorder()
					s.ServeHTTP(w, req)
					allowed := org == "acme" && (role == "developer" || role == "platform" || role == "approver" || role == "auditor" && (resource == "systems" || resource == "evaluations"))
					if (w.Code == 200) != allowed {
						t.Fatalf("%d %s", w.Code, w.Body.String())
					}
					if strings.Contains(w.Body.String(), "foreign-model") {
						t.Fatal("tenant leak")
					}
				})
			}
		}
	}
}

func TestKeysProjectionAndReadOnly(t *testing.T) {
	keys := storetest.NewAPIKeys()
	_ = keys.Create(t.Context(), store.APIKey{ID: "id", Name: "key", Tenant: "tenant-acme-nonprod", HMAC: []byte("private-hmac"), HMACKeyID: "private-pepper"})
	s := &Server{Keys: keys, Auth: auth{identity.User{Subject: "alice", Groups: []string{"aep-acme-developer"}}}}
	for _, method := range []string{"GET", "POST", "PATCH", "DELETE"} {
		req := httptest.NewRequestWithContext(t.Context(), method, "/v1/organizations/acme/ai/keys", nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if method == "GET" {
			if w.Code != 200 || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "HMAC") {
				t.Fatal(w.Body.String())
			}
		} else if w.Code != 405 {
			t.Fatal(w.Code)
		}
	}
}

type usageStub struct{ tenant string }

func (s *usageStub) SumByTenant(_ context.Context, tenant string, _, _ time.Time) ([]store.TokenTotals, error) {
	s.tenant = tenant
	return []store.TokenTotals{}, nil
}

func TestUsageRoleAndTier(t *testing.T) {
	for _, role := range []string{"finance", "auditor", "developer"} {
		usage := &usageStub{}
		s := &Server{Usage: usage, Auth: auth{identity.User{Subject: "alice", Groups: []string{"aep-acme-" + role}}}}
		req := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/organizations/acme/ai/usage?tier=prod", nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if role == "auditor" {
			if w.Code != 403 || usage.tenant != "" {
				t.Fatal("auditor read usage")
			}
		} else if w.Code != 200 || usage.tenant != "tenant-acme-prod" {
			t.Fatal(w.Code, usage.tenant)
		}
	}
}
