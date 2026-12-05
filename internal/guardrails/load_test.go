package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/store/pgtest"
)

// TestPostgresWorkerLoad measures the actual worker + transit + journal path.
// Opt-in Kubernetes mode includes real policy/system reads and TokenReview.
func TestPostgresWorkerLoad(t *testing.T) {
	workerURL := os.Getenv("COZYAI_TEST_GUARDRAILS_WORKER_URL")
	baoURL := os.Getenv("COZYAI_TEST_OPENBAO_URL")
	if workerURL == "" || baoURL == "" {
		t.Skip("real worker/transit integration not configured")
	}
	pool := pgtest.Pool(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(os.Getenv("COZYAI_TEST_OPENBAO_TOKEN")), 0o600); err != nil { // #nosec G703 -- Path is controlled by the isolated test runner, not an HTTP caller.
		t.Fatal(err)
	}
	journal := &contentlog.Store{Pool: pool, Crypto: &contentlog.Transit{URL: baoURL, TokenFile: token, Client: contentlog.HTTPClient()}}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	system := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "AISystem", "metadata": map[string]any{"name": "load", "namespace": "tenant-load", "uid": fmt.Sprintf("load-%d", time.Now().UnixNano()), "finalizers": []any{ContentFinalizer}}, "spec": map[string]any{"contentLogging": "off", "riskClass": "high"}}}
	policy := &ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "load", Namespace: "tenant-load"}, Spec: ai.AIGuardrailsSpec{Model: "load", Tier: "prod", AISystem: "load", TimeoutMillis: 1000, Injection: "block", PII: map[string]ai.GuardrailAction{"EMAIL_ADDRESS": "mask"}}}
	var cl client.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, policy).Build()
	bearer := ""
	var protect func(http.Handler) http.Handler
	realAPI := os.Getenv("COZYAI_TEST_GUARDRAILS_KUBERNETES") == "1"
	if realAPI {
		cl, bearer, protect = realLoadPolicy(t, scheme, system, policy, journal)
	}
	// The system default is off: only the organization policy enables the
	// encrypted rows asserted below, exercising the override through real storage.
	organization := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: system.GetNamespace()}, Spec: ai.AIOrganizationPolicySpec{
		AllowedModels: ai.OrganizationModels{Names: []string{"load"}}, ModelRequirements: ai.OrganizationModelRequirements{MaxRiskClass: "high"},
		Guardrails: &ai.OrganizationGuardrails{Policy: policy.Name, FailMode: "closed"}, ContentLogging: "encrypted-full",
	}}
	if err := cl.Create(t.Context(), organization); err != nil {
		t.Fatalf("organization policy fixture: %v", err)
	}
	// Fail before starting load if discovery/RBAC/schemas are incomplete.
	if _, _, err := (KubernetesPolicies{Reader: cl}).ResolveSnapshot(t.Context(), system.GetNamespace(), "load"); err != nil {
		t.Fatalf("policy preflight: %v", err)
	}
	svc := &Service{Policies: KubernetesPolicies{Reader: cl}, Inspector: Worker{URL: workerURL, Client: contentlog.HTTPClient()}, Recorder: ContentRecorder{Client: cl, Store: journal}}
	var handler http.Handler = svc
	if protect != nil {
		handler = protect(handler)
	}
	server := httptest.NewTLSServer(handler)
	defer server.Close()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = journal.Destroy(ctx, string(system.GetUID()))
	}()
	const total = 200
	times := make([]time.Duration, total)
	errs := make(chan error, total)
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := worker; i < total; i += 4 {
				body, _ := json.Marshal(Request{Phase: "pre", Tenant: system.GetNamespace(), Model: "load", Body: json.RawMessage(`{"text":"Summarize the benefits of renewable energy in three sentences."}`)})
				start := time.Now()
				request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/internal/guardrails/v1/check", bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				if bearer != "" {
					request.Header.Set("Authorization", "Bearer "+bearer)
				}
				resp, err := server.Client().Do(request)
				if err != nil {
					errs <- err
					continue
				}
				var decision Decision
				decodeErr := json.NewDecoder(resp.Body).Decode(&decision)
				_ = resp.Body.Close()
				times[i] = time.Since(start)
				if decodeErr != nil || resp.StatusCode != http.StatusOK || decision.Action != "allow" || decision.PolicyUID != string(organization.UID) || decision.PolicyGeneration != organization.Generation {
					errs <- fmt.Errorf("request failed: status=%d action=%s error=%w", resp.StatusCode, decision.Action, decodeErr)
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	slices.Sort(times)
	p95 := times[189]
	t.Logf("E3 real worker/transit/Postgres: requests=%d concurrency=4 p95=%s threshold=1500ms realKubernetes=%t", total, p95, realAPI)
	if p95 > 1500*time.Millisecond {
		t.Fatalf("added latency budget exceeded: %s", p95)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM content_logs WHERE mode='encrypted-full'").Scan(&count); err != nil || count != total {
		t.Fatalf("content count=%d err=%v", count, err)
	}
}

func realLoadPolicy(t *testing.T, scheme *runtime.Scheme, system *unstructured.Unstructured, policy *ai.AIGuardrails, journal *contentlog.Store) (client.Client, string, func(http.Handler) http.Handler) {
	t.Helper()
	_ = corev1.AddToScheme(scheme)
	cfg := ctrl.GetConfigOrDie()
	// Match the bounded production clients in cmd/guardrails.
	cfg.QPS, cfg.Burst = KubernetesReadQPS, KubernetesReadBurst
	// Match rest.InClusterConfig in cmd/guardrails. controller-runtime's
	// kubeconfig loader otherwise disables client-side rate limiting.
	cfg.QPS, cfg.Burst = 0, 0
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	namespace := fmt.Sprintf("guardrails-load-%d", time.Now().UnixNano())
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err = cl.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// This fixture owns the preinstalled finalizer and destroys its key first.
		if err := journal.Destroy(ctx, string(system.GetUID())); err != nil {
			t.Error(err)
			return
		}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(system), system); err == nil {
			system.SetFinalizers(nil)
			if err = cl.Update(ctx, system); err != nil {
				t.Error(err)
			}
		}
		_ = cl.Delete(ctx, ns)
	})
	system.SetUID("")
	system.SetResourceVersion("")
	policy.ResourceVersion = ""
	policy.Spec.Injection = ""
	policy.Spec.TimeoutMillis = 0
	system.SetNamespace(namespace)
	policy.Namespace = namespace
	_ = unstructured.SetNestedField(system.Object, "test-owner", "spec", "owner")
	_ = unstructured.SetNestedField(system.Object, "load acceptance", "spec", "purpose")
	_ = unstructured.SetNestedField(system.Object, "deployer", "spec", "role")
	if err = cl.Create(t.Context(), system); err != nil {
		t.Fatal(err)
	}
	if err = cl.Create(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if policy.Spec.StreamMillis != 5000 || policy.Spec.TimeoutMillis != 1000 || policy.Spec.Injection != "block" {
		t.Fatalf("API did not apply policy defaults: %+v", policy.Spec)
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: namespace}}
	if err = cl.Create(t.Context(), sa); err != nil {
		t.Fatal(err)
	}
	token, err := kube.CoreV1().ServiceAccounts(namespace).CreateToken(t.Context(), sa.Name, &authv1.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bearer := token.Status.Token
	protect := (Auth{Kubernetes: kube, GatewayUser: "system:serviceaccount:" + namespace + ":gateway"}).Protect

	return cl, bearer, protect
}
