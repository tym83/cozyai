package guardrails

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/store/pgtest"
)

// The human identity provider is a TokenReview fixture. TLS, ChangeRequest
// storage, HTTP handler, authorization, Postgres and transit are real.
func TestKubernetesContentHTTP(t *testing.T) {
	if os.Getenv("COZYAI_CONTENT_LIFECYCLE_E2E") != "1" {
		t.Skip("disposable Kubernetes/transit not configured")
	}
	pool := pgtest.Pool(t)
	token := filepath.Join(t.TempDir(), "bao-token")
	if err := os.WriteFile(token, []byte(os.Getenv("COZYAI_TEST_OPENBAO_TOKEN")), 0o600); err != nil { // #nosec G703 -- Path is controlled by the isolated test runner, not an HTTP caller.
		t.Fatal(err)
	}
	store := &contentlog.Store{Pool: pool, Crypto: &contentlog.Transit{URL: os.Getenv("COZYAI_TEST_OPENBAO_URL"), TokenFile: token, Client: contentlog.HTTPClient()}}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	cl, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	org := fmt.Sprintf("guardrails-read-%d", time.Now().UnixNano())
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-" + org}}
	if err = cl.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = cl.Delete(ctx, ns)
	})
	sys := contentlog.System{UID: org, Tenant: ns.Name + "-prod", Name: "system", Mode: "encrypted-full", Retention: 24 * time.Hour}
	secret := []byte(`{"text":"private content fixture 4111111111111111"}`)
	if err = store.Write(t.Context(), sys, "pre", "mask", secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = store.Destroy(ctx, sys.UID)
	})
	var id string
	if err = pool.QueryRow(t.Context(), "SELECT id FROM content_logs WHERE system_uid=$1", sys.UID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	grant := approvedRequest()
	grant.SetNamespace(ns.Name)
	_ = unstructured.SetNestedField(grant.Object, org, "spec", "organization")
	_ = unstructured.SetNestedField(grant.Object, "test disclosure", "spec", "justification")
	_ = unstructured.SetNestedField(grant.Object, "system", "spec", "target", "name")
	_ = unstructured.SetNestedField(grant.Object, "prod", "spec", "target", "environment")
	_ = unstructured.SetNestedField(grant.Object, sys.Tenant, "spec", "desired", "namespace")
	_ = unstructured.SetNestedField(grant.Object, sys.UID, "spec", "desired", "systemUID")
	approvals, _, _ := unstructured.NestedSlice(grant.Object, "status", "approvals")
	approvals[0].(map[string]any)["groups"] = []any{"aep-" + org + "-auditor"}
	for _, approval := range approvals {
		approval.(map[string]any)["time"] = time.Now().UTC().Format(time.RFC3339)
	}
	delete(grant.Object, "status")
	if err = cl.Create(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	setPhase := func(phase string) {
		t.Helper()
		grant.Object["status"] = map[string]any{"phase": phase, "approvals": approvals}
		if err := cl.Status().Update(t.Context(), grant); err != nil {
			t.Fatal(err)
		}
	}

	kube := kubefake.NewClientset()
	kube.PrependReactor("create", "tokenreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
		bearer := action.(ktesting.CreateAction).GetObject().(*authv1.TokenReview).Spec.Token
		actor := ""
		if bearer == "human-reader-fixture" {
			actor = "reader"
		}
		if bearer == "other-human-fixture" {
			actor = "other-reader"
		}
		return true, &authv1.TokenReview{Status: authv1.TokenReviewStatus{Authenticated: actor != "", User: authv1.UserInfo{Username: actor}}}, nil
	})
	mux := http.NewServeMux()
	mux.Handle("GET /internal/guardrails/v1/content/{tenant}/{id}", ContentHandler{Auth: Auth{Kubernetes: kube}, Store: store, Grants: ChangeRequests{Reader: cl}})
	server := httptest.NewUnstartedServer(mux)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	server.StartTLS()
	defer server.Close()
	httpClient := server.Client()
	transport := httpClient.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}
	httpClient = &http.Client{Transport: transport, Timeout: 5 * time.Second}
	defer transport.CloseIdleConnections()
	path := server.URL + "/internal/guardrails/v1/content/" + sys.Tenant + "/" + id + "?request=" + url.QueryEscape(ns.Name+"/read")
	anonymousRequest, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if response, err := server.Client().Do(anonymousRequest); err == nil {
		_ = response.Body.Close()
		t.Fatal("missing mTLS accepted")
	}
	read := func(bearer string, want int) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d want=%d cache=%q", resp.StatusCode, want, resp.Header.Get("Cache-Control"))
		}
		if want == 200 {
			if string(body) != string(secret) {
				t.Fatal("incorrect decrypted content")
			}
		} else if strings.Contains(string(body), "private content") || strings.Contains(string(body), "4111111111111111") {
			t.Fatal("denial disclosed content")
		}
	}
	read("", 403)
	read("invalid", 403)
	read("human-reader-fixture", 403)
	setPhase("Approved")
	read("other-human-fixture", 403)
	read("human-reader-fixture", 200)
	var access int
	if err = pool.QueryRow(t.Context(), "SELECT count(*) FROM guardrail_audit_outbox WHERE event->>'action'='content-log-access'").Scan(&access); err != nil || access != 1 {
		t.Fatalf("disclosure audit count=%d err=%v", access, err)
	}
	// Prove the HTTP response never exposes plaintext if the disclosure audit cannot commit.
	if _, err = pool.Exec(t.Context(), `CREATE FUNCTION deny_content_access_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.event->>'action'='content-log-access' THEN RAISE EXCEPTION 'injected audit failure'; END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(t.Context(), "CREATE TRIGGER deny_content_access BEFORE INSERT ON guardrail_audit_outbox FOR EACH ROW EXECUTE FUNCTION deny_content_access_audit()"); err != nil {
		t.Fatal(err)
	}
	read("human-reader-fixture", 403)
	if _, err = pool.Exec(t.Context(), "DROP TRIGGER deny_content_access ON guardrail_audit_outbox"); err != nil {
		t.Fatal(err)
	}
	setPhase("Rejected")
	read("human-reader-fixture", 403)
	setPhase("Approved")
	if err = store.Destroy(t.Context(), sys.UID); err != nil {
		t.Fatal(err)
	}
	read("human-reader-fixture", 403)
	t.Log("E4 HTTP: mTLS required; anonymous/invalid/pending/wrong actor/revoked/audit failure/destroyed deny without content; approved read commits audit before disclosure")
}
