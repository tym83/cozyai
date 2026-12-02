package identity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// FakeIssuer is an OIDC issuer with discovery and JWKS.
type fakeIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fi := &fakeIssuer{key: key}
	mux := http.NewServeMux()
	fi.srv = httptest.NewServer(mux)
	t.Cleanup(fi.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": fi.srv.URL, "jwks_uri": fi.srv.URL + "/jwks",
			"authorization_endpoint": fi.srv.URL + "/auth", "token_endpoint": fi.srv.URL + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	return fi
}

func (fi *fakeIssuer) token(t *testing.T, claims map[string]any) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: fi.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]any{"iss": fi.srv.URL, "aud": "cozyai", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
	for k, v := range claims {
		base[k] = v
	}
	s, err := jwt.Signed(sig).Claims(base).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOIDC(t *testing.T) {
	ctx := context.Background()
	fi := newFakeIssuer(t)
	o, err := NewOIDC(ctx, OIDCConfig{IssuerURL: fi.srv.URL, ClientID: "cozyai", UsernamePrefix: "keycloak:"})
	if err != nil {
		t.Fatal(err)
	}
	tok := fi.token(t, map[string]any{
		"sub": "u-1", "preferred_username": "alice",
		"groups": []string{"/tenant-acme-use", "tenant-globex-admin", "unrelated", "tenant-x-super-admin"},
		"act":    map[string]any{"sub": "chat-ui"},
	})
	u, err := o.Authenticate(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if u.Subject != "u-1" || u.Username != "keycloak:alice" || u.Actor != "chat-ui" {
		t.Fatalf("user %+v", u)
	}
	want := []Membership{{"tenant-acme", "use"}, {"tenant-globex", "admin"}, {"tenant-x", "super-admin"}}
	if len(u.Memberships) != 3 || u.Memberships[0] != want[0] || u.Memberships[1] != want[1] || u.Memberships[2] != want[2] {
		t.Fatalf("memberships %+v", u.Memberships)
	}
	if tn, err := u.TenantFor("", RoleUse); err != nil || tn != "tenant-acme" {
		t.Fatalf("TenantFor use: %q %v", tn, err)
	}
	if _, err := u.TenantFor("", RoleUse, RoleAdmin); err == nil {
		t.Fatal("ambiguous tenant accepted")
	}
	if tn, err := u.TenantFor("tenant-globex", RoleUse, RoleAdmin); err != nil || tn != "tenant-globex" {
		t.Fatalf("TenantFor explicit: %v", err)
	}
	if _, err := u.TenantFor("tenant-other", RoleUse); err == nil {
		t.Fatal("foreign tenant accepted")
	}

	// Wrong audience, expired, foreign issuer, garbage.
	bad := fi.token(t, map[string]any{"sub": "u", "aud": "other"})
	if _, err := o.Authenticate(ctx, bad); err == nil || errors.Is(err, ErrNotRecognised) {
		t.Fatalf("wrong audience: %v", err)
	}
	exp := fi.token(t, map[string]any{"sub": "u", "exp": time.Now().Add(-time.Minute).Unix()})
	if _, err := o.Authenticate(ctx, exp); err == nil {
		t.Fatal("expired token accepted")
	}
	other := newFakeIssuer(t)
	if _, err := o.Authenticate(ctx, other.token(t, map[string]any{"sub": "u"})); !errors.Is(err, ErrNotRecognised) {
		t.Fatalf("foreign issuer: %v", err)
	}
	// A token claiming our issuer but signed by another key.
	forged := other.token(t, map[string]any{"sub": "u", "iss": fi.srv.URL})
	if _, err := o.Authenticate(ctx, forged); err == nil || errors.Is(err, ErrNotRecognised) {
		t.Fatalf("forged token: %v", err)
	}
	if _, err := o.Authenticate(ctx, "sk-cozy-x"); !errors.Is(err, ErrNotRecognised) {
		t.Fatal("non-JWT recognised")
	}
}

func TestTokenReviewAndSAR(t *testing.T) {
	ctx := context.Background()
	cs := fake.NewClientset()
	cs.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tr := a.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview)
		if tr.Spec.Token == "sa-token" {
			tr.Status.Authenticated = true
			tr.Status.User = authnv1.UserInfo{Username: "system:serviceaccount:tenant-acme:ci", Groups: []string{"system:serviceaccounts"}}
		}
		return true, tr, nil
	})
	cs.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sar := a.(k8stesting.CreateAction).GetObject().(*authzv1.SubjectAccessReview)
		ra := sar.Spec.ResourceAttributes
		sar.Status.Allowed = sar.Spec.User == "system:serviceaccount:tenant-acme:ci" && ra.Namespace == "tenant-acme" && ra.Resource == "apikeys" && ra.Group == "ai.aenix.io"
		return true, sar, nil
	})
	chain := Chain{nil, &TokenReviewer{Client: cs}}
	u, err := chain.Authenticate(ctx, "sa-token")
	if err != nil || !u.ServiceAccount || u.Memberships[0].Tenant != "tenant-acme" {
		t.Fatalf("tokenreview: %+v %v", u, err)
	}
	if _, err := chain.Authenticate(ctx, "nope"); !errors.Is(err, ErrNotRecognised) {
		t.Fatalf("bad token: %v", err)
	}
	az := &SARAuthorizer{Client: cs}
	if ok, err := az.Allowed(ctx, u, "create", "tenant-acme"); !ok || err != nil {
		t.Fatalf("SAR own tenant: %v %v", ok, err)
	}
	if ok, _ := az.Allowed(ctx, u, "create", "tenant-other"); ok {
		t.Fatal("SAR other tenant allowed")
	}
}

func TestGroupAuthorizer(t *testing.T) {
	u := User{Memberships: []Membership{{"t1", RoleAdmin}, {"t2", RoleView}, {"t3", RoleUse}}}
	cases := []struct {
		verb, tenant string
		want         bool
	}{
		{"create", "t1", true}, {"delete", "t1", true}, {"list", "t2", true}, {"create", "t2", false},
		{"list", "t3", false}, {"get", "t4", false},
	}
	for _, c := range cases {
		if got, _ := (GroupAuthorizer{}).Allowed(context.Background(), u, c.verb, c.tenant); got != c.want {
			t.Errorf("%s %s = %v", c.verb, c.tenant, got)
		}
	}
}

func TestCorporateMFAAndMappings(t *testing.T) {
	fi := newFakeIssuer(t)
	a, err := NewOIDC(context.Background(), OIDCConfig{IssuerURL: fi.srv.URL, ClientID: "cozyai", RequiredACR: []string{"urn:bank:mfa"}, GroupMappings: map[string][]Membership{"bank-developers": {{Tenant: "tenant-bank", Role: RoleUse}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		acr     any
		groups  []string
		allowed bool
	}{
		{"MFA", "urn:bank:mfa", []string{"bank-developers"}, true},
		{"missing MFA", nil, []string{"bank-developers"}, false},
		{"password only", "1", []string{"bank-developers"}, false},
		{"unmapped tenant group", "urn:bank:mfa", []string{"tenant-attacker-admin"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, e := a.Authenticate(context.Background(), fi.token(t, map[string]any{"sub": "person", "acr": tc.acr, "groups": tc.groups}))
			if e == nil {
				_, e = Key(u, "")
			}
			if (e == nil) != tc.allowed {
				t.Fatalf("allowed=%v error=%v", tc.allowed, e)
			}
		})
	}
}

func TestAMRAndTokenAge(t *testing.T) {
	fi := newFakeIssuer(t)
	a, err := NewOIDC(context.Background(), OIDCConfig{IssuerURL: fi.srv.URL, ClientID: "cozyai", RequiredAMR: []string{"mfa"}, MaxTokenAgeSeconds: 300, MaxTokenLifetimeSeconds: 7200})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		claims map[string]any
		ok     bool
	}{
		{"mfa", map[string]any{"amr": []string{"pwd", "mfa"}}, true},
		{"password", map[string]any{"amr": []string{"pwd"}}, false},
		{"string instead of array", map[string]any{"amr": "mfa"}, false},
		{"stale", map[string]any{"amr": []string{"mfa"}, "iat": time.Now().Add(-301 * time.Second).Unix()}, false},
		{"future issued", map[string]any{"amr": []string{"mfa"}, "iat": time.Now().Add(time.Minute).Unix()}, false},
		{"not before", map[string]any{"amr": []string{"mfa"}, "nbf": time.Now().Add(time.Minute).Unix()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.claims["sub"] = "person"
			_, e := a.Authenticate(context.Background(), fi.token(t, tc.claims))
			if (e == nil) != tc.ok {
				t.Fatalf("ok=%v err=%v", tc.ok, e)
			}
		})
	}
}

func TestCorporateGroupPathsAreExact(t *testing.T) {
	fi := newFakeIssuer(t)
	a, err := NewOIDC(context.Background(), OIDCConfig{
		IssuerURL: fi.srv.URL, ClientID: "cozyai", RequiredACR: []string{"urn:bank:mfa"},
		GroupMappings: map[string][]Membership{
			"/bank-developers": {{Tenant: "tenant-path", Role: RoleDeveloper}},
			"bank-developers":  {{Tenant: "tenant-plain", Role: RoleDeveloper}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ group, tenant string }{
		{"/bank-developers", "tenant-path"},
		{"bank-developers", "tenant-plain"},
		{"//bank-developers", ""},
		{"/BANK-developers", ""},
	} {
		t.Run(tc.group, func(t *testing.T) {
			u, err := a.Authenticate(context.Background(), fi.token(t, map[string]any{
				"sub": "person", "acr": "urn:bank:mfa", "groups": []string{tc.group},
			}))
			if err != nil {
				t.Fatal(err)
			}
			if len(u.Groups) != 1 || u.Groups[0] != tc.group {
				t.Fatalf("group rewritten: %+v", u.Groups)
			}
			key, err := Key(u, "")
			if tc.tenant == "" {
				if err == nil {
					t.Fatal("unmapped spelling authorized")
				}
			} else if err != nil || key.Tenant != tc.tenant {
				t.Fatalf("wrong membership: %+v, %v", key, err)
			}
		})
	}
}
