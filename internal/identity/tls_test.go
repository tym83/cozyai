package identity

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/telemetry"
)

func TestTLSHandshake(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	caDER, e := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if e != nil {
		t.Fatal(e)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if e = os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); e != nil {
		t.Fatal(e)
	}
	id, _ := url.Parse("spiffe://bank.example/workload")
	issue := func(name string, client bool, expired bool) tls.Certificate {
		t.Helper()
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		cert := &x509.Certificate{SerialNumber: big.NewInt(int64(len(name) + 2)), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
		if client {
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
			cert.URIs = []*url.URL{id}
		} else {
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			cert.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		}
		if expired {
			cert.NotAfter = now.Add(-time.Second)
		}
		der, e := x509.CreateCertificate(rand.Reader, cert, ca, &key.PublicKey, caKey)
		if e != nil {
			t.Fatal(e)
		}
		kb, _ := x509.MarshalPKCS8PrivateKey(key)
		cp := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kp := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
		if e = os.WriteFile(filepath.Join(dir, name+".crt"), cp, 0o600); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(dir, name+".key"), kp, 0o600); e != nil {
			t.Fatal(e)
		}
		pair, e := tls.X509KeyPair(cp, kp)
		if e != nil {
			t.Fatal(e)
		}
		return pair
	}
	issue("server", false, false)
	valid := issue("client", true, false)
	expired := issue("expired", true, true)
	auth, tc, e := (Config{SPIFFE: map[string][]Membership{id.String(): {{Tenant: "tenant-bank", Role: RoleDeveloper}}}, TLSCertFile: filepath.Join(dir, "server.crt"), TLSKeyFile: filepath.Join(dir, "server.key"), ClientCAFile: filepath.Join(dir, "ca.crt")}).Build(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	server := httptest.NewUnstartedServer(telemetry.HTTP("identity.handshake", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, e := auth.Authenticate(r); e != nil {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(204)
	})))
	server.TLS = tc
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	for _, test := range []struct {
		name  string
		certs []tls.Certificate
		code  int
		fail  bool
	}{{"valid", []tls.Certificate{valid}, 204, false}, {"missing", nil, 401, false}, {"expired", []tls.Certificate{expired}, 0, true}} {
		t.Run(test.name, func(t *testing.T) {
			tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: test.certs, MinVersion: tls.VersionTLS12}}
			defer tr.CloseIdleConnections()
			c := &http.Client{Transport: tr, Timeout: time.Second}
			response, e := c.Get(server.URL)
			if test.fail {
				if e == nil {
					response.Body.Close()
					t.Fatal("invalid TLS client accepted")
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			defer response.Body.Close()
			if response.StatusCode != test.code {
				t.Fatalf("status %d", response.StatusCode)
			}
		})
	}
}
