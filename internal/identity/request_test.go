package identity

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestSPIFFE(t *testing.T) {
	id, _ := url.Parse("spiffe://bank.example/ns/tenant-bank/sa/inference")
	now := time.Now()
	cert := &x509.Certificate{URIs: []*url.URL{id}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute)}
	a := &Requests{SPIFFE: map[string][]Membership{id.String(): {{Tenant: "tenant-bank", Role: RoleUse}}}}
	for _, tc := range []struct {
		name         string
		tls          *tls.ConnectionState
		auth, header string
		ok           bool
	}{
		{"verified", &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}, "", "", true},
		{"unverified", &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}, "", "", false},
		{"forged header", nil, "", id.String(), false},
		{"bad bearer no fallback", &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}, "Bearer invalid", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "https://example.test/v1/models", nil)
			r.TLS = tc.tls
			r.Header.Set("Authorization", tc.auth)
			r.Header.Set("X-Forwarded-Client-Cert", tc.header)
			u, err := a.Authenticate(r)
			if (err == nil) != tc.ok {
				t.Fatalf("user=%+v error=%v", u, err)
			}
			if err == nil {
				k, e := Key(u, "")
				if e != nil || k.Tenant != "tenant-bank" || k.OwnerKind != "service" {
					t.Fatalf("key=%+v error=%v", k, e)
				}
				if _, e = Key(u, "tenant-other"); e == nil {
					t.Fatal("foreign tenant accepted")
				}
			}
		})
	}
	cert.NotAfter = now.Add(-time.Second)
	r := httptest.NewRequest("GET", "https://example.test", nil)
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
	if _, err := a.Authenticate(r); err == nil {
		t.Fatal("expired certificate accepted")
	}
	cert.NotAfter = now.Add(time.Minute)
	cert.URIs = append(cert.URIs, id)
	if _, err := a.Authenticate(r); err == nil {
		t.Fatal("ambiguous SAN accepted")
	}
}

func TestIssuerNamespacing(t *testing.T) {
	u := User{Issuer: "https://bank-a", Subject: "alice", Memberships: []Membership{{Tenant: "tenant-bank", Role: RoleUse}}}
	a, _ := Key(u, "")
	u.Issuer = "https://bank-b"
	b, _ := Key(u, "")
	if a.ID == b.ID {
		t.Fatal("issuer quota collision")
	}
}
