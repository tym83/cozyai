package security

import (
	"crypto/fips140"
	"crypto/tls"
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
	approved := map[string]bool{"crypto/hmac": true, "crypto/sha256": true, "crypto/sha512": true, "crypto/rand": true, "crypto/tls": true, "crypto/x509": true, "crypto/fips140": true, "crypto/subtle": true, "crypto": true, "crypto/rsa": true, "crypto/ecdsa": true, "crypto/elliptic": true, "crypto/aes": true, "crypto/cipher": true}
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
		os.Exit(0)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestStartupRejectsInvalidCA$")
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
			if len(fn.Body.List) > 0 {
				if expression, ok := fn.Body.List[0].(*ast.ExprStmt); ok {
					if call, ok := expression.X.(*ast.CallExpr); ok {
						if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
							if pkg, ok := selector.X.(*ast.Ident); ok {
								found = pkg.Name == "security" && selector.Sel.Name == "Startup"
							}
						}
					}
				}
			}
		}
		if !found {
			t.Errorf("%s must check policy before other work", path)
		}
	}
}
