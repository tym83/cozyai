package serverless

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store"
)

type corporateAuth struct{ role string }

func (a corporateAuth) Authenticate(context.Context, string) (identity.User, error) {
	return identity.User{Subject: "operator", Issuer: "https://bank.example", Memberships: []identity.Membership{{Tenant: "one", Role: a.role}}}, nil
}
func TestCorporateClientParity(t *testing.T) {
	for _, tc := range []struct {
		name, role, tenant, token string
		susp                      store.SuspendReason
		want                      int
	}{
		{"accepted", identity.RoleDeveloper, "one", "jwt", store.NotSuspended, 200},
		{"other tenant", identity.RoleDeveloper, "two", "jwt", store.NotSuspended, 404},
		{"viewer denied", identity.RoleViewer, "one", "jwt", store.NotSuspended, 401},
		{"budget suspension", identity.RoleDeveloper, "one", "jwt", store.SuspendedByUsage, 402},
		{"invalid static key no fallback", identity.RoleDeveloper, "one", "sk-cozy-invalid", store.NotSuspended, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer()
			s.Auth = AuthFunc(func(context.Context, string, netip.Addr) (store.APIKey, error) {
				return store.APIKey{}, ErrUnauthorized
			})
			s.Corporate = &identity.Requests{Tokens: corporateAuth{role: tc.role}}
			q := s.Jobs.(*fakeJobs)
			q.ep.Tenant = tc.tenant
			q.ep.Suspended = tc.susp
			r := httptest.NewRequest("POST", "/v2/echoendpoint01/run", strings.NewReader(`{"input":1}`))
			r.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			s.Public().ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
		})
	}
}
