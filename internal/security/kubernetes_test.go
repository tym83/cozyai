package security

import (
	"crypto/tls"
	"encoding/pem"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream/spdy"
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
	if err := os.WriteFile(bundle, pemData, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", bundle)
	input := &rest.Config{Host: server.URL, BearerToken: "test-token", TLSClientConfig: rest.TLSClientConfig{CAData: pemData}, WrapTransport: func(rt http.RoundTripper) http.RoundTripper { return kubeTestWrapper{rt} }}
	cfg, err := HardenKubernetesConfig(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(input.CAData) != len(pemData) || len(cfg.CAData) <= len(input.CAData) {
		t.Fatal("original roots mutated or corporate roots absent")
	}
	invalid := rest.CopyConfig(input)
	invalid.CAData = []byte("invalid cluster roots")
	if _, err := HardenKubernetesConfig(invalid); err == nil {
		t.Fatal("corporate bundle masked invalid cluster roots")
	}
	c, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal(response.Status)
	}
}

func TestKubernetesRejectsUnapprovedTLS12(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "")
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unapproved TLS reached application") }))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256}}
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
	if response, err := c.Get(server.URL); err == nil {
		response.Body.Close()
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
	secured := cfg.WrapTransport(original).(*retainedKubernetesTransport).RoundTripper.(*http.Transport)
	if original.TLSClientConfig.VerifyConnection != nil {
		t.Fatal("shared transport mutated")
	}
	if secured.TLSClientConfig.MinVersion != tls.VersionTLS13 || secured.TLSClientConfig.VerifyConnection == nil {
		t.Fatal("stricter TLS policy lost")
	}
	config, err := rest.TLSConfigFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := spdy.NewRoundTripper(config)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WrapTransport(upgrade) != upgrade {
		t.Fatal("SPDY upgrader identity lost")
	}
	if upgrade.TLSClientConfig().VerifyConnection == nil || upgrade.TLSClientConfig().MinVersion < tls.VersionTLS12 {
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
