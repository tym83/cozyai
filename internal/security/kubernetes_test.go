package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport/spdy"
)

type kubeTestWrapper struct{ http.RoundTripper }

func (w kubeTestWrapper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("X-Test-Wrapper", "preserved")
	return w.RoundTripper.RoundTrip(clone)
}

func TestKubernetesCorporateRootsAndTLS(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Test-Wrapper") != "preserved" {
			t.Error("authentication/wrapper lost")
		}
		if err := verifyTLSConnection(*r.TLS); err != nil {
			t.Error(err)
		}
		if r.ProtoMajor != 2 {
			t.Error("HTTP/2 lost")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	bundle := filepath.Join(t.TempDir(), "roots.pem")
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(bundle, pemData, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", bundle)
	input := &rest.Config{Host: server.URL, BearerToken: "test-token", TLSClientConfig: rest.TLSClientConfig{CAData: pemData}, WrapTransport: func(rt http.RoundTripper) http.RoundTripper { return kubeTestWrapper{rt} }}
	cfg, err := HardenKubernetesConfig(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(input.CAData) != len(pemData) || len(cfg.CAData) != len(input.CAData) {
		t.Fatal("cluster root configuration was mutated")
	}
	invalid := rest.CopyConfig(input)
	invalid.CAData = []byte("invalid cluster roots")
	invalidConfig, err := HardenKubernetesConfig(invalid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rest.HTTPClientFor(invalidConfig); err == nil {
		t.Fatal("corporate bundle masked invalid cluster roots")
	}
	c, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal(response.Status)
	}
}

func TestKubernetesRejectsUnapprovedTLS12(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "")
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unapproved TLS reached application") }))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256}} // #nosec G402 -- Negative test must offer only unapproved TLS 1.2 suites.
	server.StartTLS()
	defer server.Close()
	cfg, err := HardenKubernetesConfig(&rest.Config{Host: server.URL, TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := c.Do(req); err == nil {
		_ = response.Body.Close()
		t.Fatal("accepted unapproved cipher")
	}
}

func TestKubernetesTransportIsolationAndSPDY(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "")
	cfg, err := HardenKubernetesConfig(&rest.Config{Host: "https://api.bank.internal"})
	if err != nil {
		t.Fatal(err)
	}
	original := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}}
	secured := cfg.WrapTransport(original).(*kubernetesPolicyTransport).WrappedRoundTripper().(*http.Transport)
	if original.TLSClientConfig.VerifyConnection != nil {
		t.Fatal("shared transport mutated")
	}
	if secured.TLSClientConfig.MinVersion != tls.VersionTLS13 || secured.TLSClientConfig.VerifyConnection == nil {
		t.Fatal("stricter TLS policy lost")
	}
	wrapped, upgrade, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if wrapped != any(upgrade) {
		t.Fatal("SPDY upgrader identity lost")
	}
	holder, ok := upgrade.(interface{ TLSClientConfig() *tls.Config })
	if !ok || holder.TLSClientConfig().VerifyConnection == nil || holder.TLSClientConfig().MinVersion < tls.VersionTLS12 {
		t.Fatal("SPDY TLS policy absent")
	}
	if _, err := HardenKubernetesConfig(&rest.Config{Host: "https://api.bank.internal", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}); err == nil {
		t.Fatal("accepted disabled verification")
	}
}

// New management/workload client factories must not silently use client-go's
// independent default TLS policy instead of the bank policy.
func TestKubernetesConfigFactoriesEnforcePolicy(t *testing.T) {
	factories := map[string]bool{"GetConfig": true, "InClusterConfig": true, "BuildConfigFromFlags": true, "RESTConfigFromKubeConfig": true, "ClientConfig": true}
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				function, ok := decl.(*ast.FuncDecl)
				if !ok || function.Body == nil {
					continue
				}
				factory, guard := false, false
				ast.Inspect(function.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
						factory = factory || factories[selector.Sel.Name]
						guard = guard || selector.Sel.Name == "HardenKubernetesConfig"
					}
					return true
				})
				if factory && !guard {
					t.Errorf("%s:%s creates a Kubernetes configuration without policy", path, function.Name.Name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func kubernetesTestCertificate(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256(public)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{name}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, SubjectKeyId: id[:20]}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestKubernetesHTTPSProxyIdentity(t *testing.T) {
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{kubernetesTestCertificate(t, "api.bank.test")}}
	backend.StartTLS()
	defer backend.Close()
	var tunnels atomic.Int64
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", backend.Listener.Addr().String())
		if err != nil {
			http.Error(w, "unreachable", http.StatusBadGateway)
			return
		}
		downstream, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		tunnels.Add(1)
		_, _ = downstream.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(upstream, downstream) }()
		go func() { defer upstream.Close(); defer downstream.Close(); _, _ = io.Copy(downstream, upstream) }()
	}))
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{kubernetesTestCertificate(t, "proxy.bank.test")}}
	proxy.StartTLS()
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "corporate.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", path)
	proxyURL, _ := url.Parse(proxy.URL)
	target, _ := url.Parse(backend.URL)
	target.Host = net.JoinHostPort("api.bank.test", target.Port())
	cfg, err := HardenKubernetesConfig(&rest.Config{Host: target.String(), Proxy: http.ProxyURL(proxyURL), TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw})}})
	if err != nil {
		t.Fatal(err)
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	response, err := client.Do(testTLSRequest(t, target.String()))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || tunnels.Load() != 1 {
		t.Fatal("HTTPS proxy or origin identity failed")
	}
}

func TestKubernetesTrustBundleRotation(t *testing.T) {
	for _, corporate := range []bool{false, true} {
		name := "cluster"
		if corporate {
			name = "corporate"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			server.EnableHTTP2 = true
			server.TLS = &tls.Config{Certificates: []tls.Certificate{kubernetesTestCertificate(t, "api.bank.test")}}
			server.StartTLS()
			defer server.Close()
			path := filepath.Join(t.TempDir(), "roots.pem")
			trusted := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			write := func(data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(trusted)
			input := &rest.Config{Host: server.URL}
			t.Setenv("SSL_CERT_FILE", "")
			if corporate {
				t.Setenv("SSL_CERT_FILE", path)
			} else {
				input.CAFile = path
			}
			cfg, err := HardenKubernetesConfig(input)
			if err != nil {
				t.Fatal(err)
			}
			client, err := rest.HTTPClientFor(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			request := func() error {
				response, err := client.Do(testTLSRequest(t, server.URL))
				if response != nil {
					_ = response.Body.Close()
				}
				return err
			}
			if err := request(); err != nil {
				t.Fatal(err)
			}
			other := kubernetesTestCertificate(t, "unrelated.bank.test")
			write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate[0]}))
			// Do not close idle connections ourselves: the policy must invalidate its
			// old pool when the trust bundle changes, including persistent HTTP/2.
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			until := time.Now().Add(3 * time.Second)
			for request() == nil {
				if time.Now().After(until) {
					t.Fatal("revoked root remained trusted")
				}
				select {
				case <-t.Context().Done():
					t.Fatal("test cancelled")
				case <-ticker.C:
				}
			}
			write(trusted)
			until = time.Now().Add(3 * time.Second)
			for request() != nil {
				if time.Now().After(until) {
					t.Fatal("restored root was not reloaded")
				}
				select {
				case <-t.Context().Done():
					t.Fatal("test cancelled")
				case <-ticker.C:
				}
			}
		})
	}
}
