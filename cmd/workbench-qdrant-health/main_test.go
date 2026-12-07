package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeRequiresAuthenticatedReadyLocalServer(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"peer.fixture"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	identity := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	for _, test := range []struct {
		name                                                      string
		status                                                    int
		wrongName, noClient, noTrust, emptyKey, canceled, blocked bool
		want                                                      bool
	}{
		{name: "ready", status: 200, want: true},
		{name: "unready", status: 503},
		{name: "redirect", status: 302},
		{name: "unauthorized", status: 401},
		{name: "wrong-name", status: 200, wrongName: true},
		{name: "missing-client", status: 200, noClient: true},
		{name: "untrusted", status: 200, noTrust: true},
		{name: "empty-key", status: 200, emptyKey: true},
		{name: "canceled", status: 200, canceled: true},
		{name: "stalled-headers", blocked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.blocked {
					<-r.Context().Done()
					return
				}
				if r.URL.Path != "/readyz" || r.Method != http.MethodGet || r.Header.Get("api-key") != "reader" {
					t.Error("incorrect readiness request")
				}
				w.Header().Set("Location", "/readyz")
				w.WriteHeader(test.status)
			}))
			server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{identity}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
			server.StartTLS()
			defer server.Close()
			config := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "peer.fixture", Certificates: []tls.Certificate{identity}}
			if test.wrongName {
				config.ServerName = "other.fixture"
			}
			if test.noClient {
				config.Certificates = nil
			}
			if test.noTrust {
				config.RootCAs = x509.NewCertPool()
			}
			apiKey := "reader"
			if test.emptyKey {
				apiKey = ""
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.canceled {
				cancel()
			}
			if err := probe(ctx, server.URL+"/readyz", config, apiKey); (err == nil) != test.want {
				t.Fatalf("probe error = %v, want success %v", err, test.want)
			}
		})
	}
}
