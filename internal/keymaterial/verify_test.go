package keymaterial

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/storetest"
)

func TestSharedVerification(t *testing.T) {
	ctx := context.Background()
	ring, _ := NewKeyring("new", map[string][]byte{"new": bytes.Repeat([]byte("n"), 32), "old": bytes.Repeat([]byte("o"), 32)})
	st := storetest.NewAPIKeys()
	k := store.APIKey{ID: "key", Tenant: "tenant-a", HMACKeyID: "old", HMAC: ring.Sum("old", "external-material"), AllowedModels: []string{"endpoint"}, AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
	if err := st.Create(ctx, k); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:123"
	req.Header.Set("X-Forwarded-For", "192.0.2.2")
	addr := ClientAddress(req, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	got, err := Verify(ctx, st, ring, "external-material", addr)
	if err != nil || !Visible(got, "tenant-a") || Visible(got, "tenant-b") || !Allowed(got, "endpoint") || Allowed(got, "other") {
		t.Fatal(got, err)
	}
	if _, err = Verify(ctx, st, ring, "external-material", ClientAddress(req, nil)); err == nil {
		t.Fatal("untrusted forwarding accepted")
	}
	expired := time.Now().Add(-time.Hour)
	got.ExpiresAt = &expired
	if Validate(got, addr, time.Now()) == nil {
		t.Fatal("expired key accepted")
	}
	if err = st.Revoke(ctx, k.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = Verify(ctx, st, ring, "external-material", addr); err == nil {
		t.Fatal("revoked key accepted")
	}
}
