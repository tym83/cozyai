package security

import (
	"crypto/fips140"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	if err := Check(); err != nil {
		t.Fatal(err)
	}
	old := RequiredModule
	defer func() { RequiredModule = old }()
	RequiredModule = "invalid-module"
	if Check() == nil {
		t.Fatal("accepted wrong module")
	}
	if fips140.Enabled() {
		RequiredModule = fips140.Version()
		if err := Check(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTLSPolicy(t *testing.T) {
	c := TLSConfig()
	if c.MinVersion != tls.VersionTLS12 || len(c.CipherSuites) != 4 {
		t.Fatal(c)
	}
	for _, s := range c.CipherSuites {
		if !strings.Contains(tls.CipherSuiteName(s), "GCM") {
			t.Fatal(s)
		}
	}
}

// Deny cryptographic primitives outside the reviewed platform allow-list. This
// complements execution under GODEBUG=fips140=only, which catches dependencies.
func TestApprovedAlgorithms(t *testing.T) {
	approved := map[string]bool{"crypto/hmac": true, "crypto/sha256": true, "crypto/sha512": true, "crypto/rand": true, "crypto/tls": true, "crypto/x509": true, "crypto/fips140": true, "crypto/subtle": true, "crypto": true, "crypto/rsa": true, "crypto/ecdsa": true, "crypto/elliptic": true, "crypto/aes": true, "crypto/cipher": true,
		// Ed25519 is part of the Go FIPS 140-3 module (FIPS 186-5); ssh.go only
		// type-switches on it and rejects it as an SSH key in FIPS mode.
		"crypto/ed25519": true}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch selector.Sel.Name {
				case "NewSHA1", "NewMD5", "NewScript", "WithoutEnforcement":
					t.Errorf("unapproved or bypassing crypto call %s in %s", selector.Sel.Name, path)
				}
				return true
			})
			for _, i := range f.Imports {
				v, _ := strconv.Unquote(i.Path.Value)
				if (strings.HasPrefix(v, "crypto/") && !approved[v]) || (strings.HasPrefix(v, "golang.org/x/crypto/") && v != "golang.org/x/crypto/ssh") {
					t.Errorf("unreviewed crypto import %s in %s", v, path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartupRejectsInvalidCA(t *testing.T) {
	if os.Getenv("COZYAI_SECURITY_SUBPROCESS") == "invalid-ca" {
		Startup()
		return
	}
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartupRejectsInvalidCA$") // #nosec G204 G702 -- Re-executes this test binary with a fixed test filter.
	command.Env = append(os.Environ(), "COZYAI_SECURITY_SUBPROCESS=invalid-ca", "SSL_CERT_FILE="+filepath.Join(t.TempDir(), "missing.pem"))
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "configured corporate CA bundle is unreadable or invalid") {
		t.Fatalf("invalid CA did not fail startup: %s (%v)", output, err)
	}
}

func TestEveryEntrypointChecksPolicy(t *testing.T) {
	paths, err := filepath.Glob("../../cmd/*/main.go")
	if err != nil || len(paths) == 0 {
		t.Fatal("entry points missing", err)
	}
	for _, path := range paths {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "main" {
				continue
			}
			if len(fn.Body.List) == 0 {
				continue
			}
			expression, ok := fn.Body.List[0].(*ast.ExprStmt)
			if !ok {
				continue
			}
			call, ok := expression.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			pkg, ok := selector.X.(*ast.Ident)
			found = ok && pkg.Name == "security" && selector.Sel.Name == "Startup"
		}
		if !found {
			t.Errorf("%s must check policy before other work", path)
		}
	}
}

func TestNegotiatedTLSPolicy(t *testing.T) {
	for _, test := range []struct {
		name           string
		version, suite uint16
		allowed        bool
	}{
		{"tls12", tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, true},
		{"tls13", tls.VersionTLS13, tls.TLS_AES_256_GCM_SHA384, true},
		{"chacha13", tls.VersionTLS13, tls.TLS_CHACHA20_POLY1305_SHA256, false},
		{"chacha12", tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, false},
		{"cbc", tls.VersionTLS12, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, false},
		{"old", tls.VersionTLS11, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, resumed := range []bool{false, true} {
				state := tls.ConnectionState{Version: test.version, CipherSuite: test.suite, DidResume: resumed}
				if err := TLSConfig().VerifyConnection(state); (err == nil) != test.allowed {
					t.Fatalf("resumed=%v allowed=%v: %v", resumed, test.allowed, err)
				}
			}
		})
	}
	sentinel := errors.New("workload identity refused")
	c := &tls.Config{VerifyConnection: func(tls.ConnectionState) error { return sentinel }}
	ApplyTLSConfig(c)
	if err := c.VerifyConnection(tls.ConnectionState{Version: tls.VersionTLS13, CipherSuite: tls.TLS_AES_128_GCM_SHA256}); !errors.Is(err, sentinel) {
		t.Fatalf("identity callback lost: %v", err)
	}
}

func TestCorporateTLSConfigPreservesPeerRoots(t *testing.T) {
	peer := kubernetesTestCertificate(t, "peer.bank.test")
	bank := kubernetesTestCertificate(t, "proxy.bank.test")
	peerCert, err := x509.ParseCertificate(peer.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	bankCert, err := x509.ParseCertificate(bank.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(peerCert)
	path := filepath.Join(t.TempDir(), "bank.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bankCert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", path)
	config, err := CorporateTLSConfig(roots)
	if err != nil {
		t.Fatal(err)
	}
	if config.RootCAs == roots || config.MinVersion != tls.VersionTLS12 || config.VerifyConnection == nil {
		t.Fatal("shared roots mutated or TLS policy lost")
	}
	for _, cert := range []*x509.Certificate{peerCert, bankCert} {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: config.RootCAs, DNSName: cert.DNSNames[0]}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bankCert.Verify(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Fatal("corporate root leaked into caller pool")
	}
	if err := os.WriteFile(path, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CorporateTLSConfig(roots); err == nil {
		t.Fatal("invalid corporate bundle accepted")
	}
}
