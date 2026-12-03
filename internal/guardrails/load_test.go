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
	"sort"
	"sync"
	"testing"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/store/pgtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestPostgresWorkerLoad measures the actual worker + transit + journal path.
// Kubernetes policy/identity latency is excluded; the stand driver covers it.
func TestPostgresWorkerLoad(t *testing.T) {
	workerURL := os.Getenv("COZYAI_TEST_GUARDRAILS_WORKER_URL")
	baoURL := os.Getenv("COZYAI_TEST_OPENBAO_URL")
	if workerURL == "" || baoURL == "" {
		t.Skip("real worker/transit integration not configured")
	}
	pool := pgtest.Pool(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(os.Getenv("COZYAI_TEST_OPENBAO_TOKEN")), 0600); err != nil {
		t.Fatal(err)
	}
	journal := &contentlog.Store{Pool: pool, Crypto: &contentlog.Transit{URL: baoURL, TokenFile: token, Client: contentlog.HTTPClient()}}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	scheme.AddKnownTypeWithName(SystemGVK, &unstructured.Unstructured{})
	system := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "AISystem", "metadata": map[string]any{"name": "load", "namespace": "tenant-load", "uid": fmt.Sprintf("load-%d", time.Now().UnixNano()), "finalizers": []any{ContentFinalizer}}, "spec": map[string]any{"contentLogging": "encrypted-full", "riskClass": "high"}}}
	policy := &ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "load", Namespace: "tenant-load"}, Spec: ai.AIGuardrailsSpec{Model: "load", Tier: "prod", AISystem: "load", TimeoutMillis: 1000, Injection: "block", PII: map[string]ai.GuardrailAction{"EMAIL_ADDRESS": "mask"}}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, policy).Build()
	svc := &Service{Policies: KubernetesPolicies{Reader: cl}, Inspector: Worker{URL: workerURL, Client: contentlog.HTTPClient()}, Recorder: ContentRecorder{Client: cl, Store: journal}}
	server := httptest.NewTLSServer(svc)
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
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := worker; i < total; i += 4 {
				body, _ := json.Marshal(Request{Phase: "pre", Tenant: "tenant-load", Model: "load", Body: json.RawMessage(`{"text":"Summarize the benefits of renewable energy in three sentences."}`)})
				start := time.Now()
				resp, err := server.Client().Post(server.URL+"/internal/guardrails/v1/check", "application/json", bytes.NewReader(body))
				if err != nil {
					errs <- err
					continue
				}
				var decision Decision
				decodeErr := json.NewDecoder(resp.Body).Decode(&decision)
				resp.Body.Close()
				times[i] = time.Since(start)
				if decodeErr != nil || resp.StatusCode != http.StatusOK || decision.Action != "allow" {
					errs <- fmt.Errorf("request failed: status=%d action=%s error=%v", resp.StatusCode, decision.Action, decodeErr)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	p95 := times[189]
	t.Logf("E3 real worker/transit/Postgres: requests=%d concurrency=4 p95=%s threshold=1500ms", total, p95)
	if p95 > 1500*time.Millisecond {
		t.Fatalf("added latency budget exceeded: %s", p95)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM content_logs WHERE mode='encrypted-full'").Scan(&count); err != nil || count != total {
		t.Fatalf("content count=%d err=%v", count, err)
	}
}
