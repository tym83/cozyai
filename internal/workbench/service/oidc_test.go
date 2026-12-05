package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// keySet isolates claims validation; production uses the issuer's JWKS verifier.
type keySet struct{}

func (keySet) VerifySignature(_ context.Context, raw string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.Split(raw, ".")[1])
}

func TestOIDCClaimsAndRevocationBound(t *testing.T) {
	now := time.Now().UTC()
	verifier := oidc.NewVerifier("https://id.example", keySet{}, &oidc.Config{ClientID: "gateway"})
	auth := OIDC{Verifier: verifier, Tenant: "tenant-bank", RequiredGroup: "bank-users"}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		allow  bool
	}{
		{"fresh", func(map[string]any) {}, true},
		{"old membership", func(c map[string]any) { c["iat"] = now.Add(-14 * time.Minute).Unix() }, false},
		{"wrong group", func(c map[string]any) { c["groups"] = []string{"other-bank"} }, false},
		{"wrong audience", func(c map[string]any) { c["aud"] = "other" }, false},
		{"expired", func(c map[string]any) { c["exp"] = now.Add(-time.Second).Unix() }, false},
		{"missing subject", func(c map[string]any) { delete(c, "sub") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := map[string]any{"iss": "https://id.example", "aud": "gateway", "sub": "alice", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "groups": []string{"bank-users", "risk"}}
			tc.change(c)
			b, _ := json.Marshal(c)
			raw := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
			p, err := auth.Authenticate(t.Context(), raw)
			if (err == nil) != tc.allow {
				t.Fatalf("%+v %v", p, err)
			}
			if tc.allow && p.ValidUntil.After(now.Add(14*time.Minute)) {
				t.Fatal("membership lease exceeds revocation bound")
			}
		})
	}
}
