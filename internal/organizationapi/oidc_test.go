package organizationapi

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/store/storetest"
)

func TestOIDCOrganizationIsolation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	issuer := httptest.NewServer(mux)
	defer issuer.Close()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/jwks", "authorization_endpoint": issuer.URL + "/auth", "token_endpoint": issuer.URL + "/token", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	auth, err := identity.NewOIDC(t.Context(), identity.OIDCConfig{IssuerURL: issuer.URL, ClientID: "cozyai"})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Auth: auth, Keys: storetest.NewAPIKeys()}
	for _, tc := range []struct {
		name, group, audience string
		expiry                time.Time
		status                int
	}{
		{"own", "/aep-acme-developer", "cozyai", time.Now().Add(time.Hour), 200},
		{"other org", "aep-other-developer", "cozyai", time.Now().Add(time.Hour), 403},
		{"project", "aep-acme-project-developer", "cozyai", time.Now().Add(time.Hour), 403},
		{"wrong audience", "aep-acme-developer", "another-api", time.Now().Add(time.Hour), 401},
		{"expired", "aep-acme-developer", "cozyai", time.Now().Add(-time.Hour), 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := jwt.Signed(signer).Claims(map[string]any{"iss": issuer.URL, "aud": tc.audience, "sub": "alice", "exp": tc.expiry.Unix(), "groups": []string{tc.group}}).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/organizations/acme/ai/keys?tier=prod", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
}
