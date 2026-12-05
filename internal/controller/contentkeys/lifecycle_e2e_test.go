package contentkeys

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/store/pgtest"
)

type outageTransport struct {
	down atomic.Bool
	base http.RoundTripper
}

func (r *outageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.down.Load() {
		return nil, errors.New("injected transit network outage")
	}
	return r.base.RoundTrip(req)
}

// Runs only against an explicitly opted-in disposable Kubernetes cluster.
// Namespace deletion uses the real namespace controller, not envtest/fake GC.
func TestKubernetesContentLifecycle(t *testing.T) {
	if os.Getenv("COZYAI_CONTENT_LIFECYCLE_E2E") != "1" {
		t.Skip("disposable cluster not configured")
	}
	pool := pgtest.Pool(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(os.Getenv("COZYAI_TEST_OPENBAO_TOKEN")), 0o600); err != nil { // #nosec G703 -- Path is supplied by the isolated test runner, never an HTTP caller.
		t.Fatal(err)
	}
	transport := &outageTransport{base: http.DefaultTransport}
	bao := &contentlog.Transit{URL: os.Getenv("COZYAI_TEST_OPENBAO_URL"), TokenFile: token, Client: &http.Client{Transport: transport, Timeout: 2 * time.Second}}
	store := &contentlog.Store{Pool: pool, Crypto: bao}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := ctrl.GetConfigOrDie()
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := Setup(mgr, core.Options{ContentKeys: store}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})
	wait := func(label string, condition func() bool) {
		t.Helper()
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		t.Fatalf("%s did not converge within 60s", label)
	}
	type record struct {
		system      contentlog.System
		key, cipher string
	}
	var records []record
	create := func(namespace string) (*unstructured.Unstructured, record) {
		t.Helper()
		obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvk.GroupVersion().String(), "kind": "AISystem", "metadata": map[string]any{"name": "content", "namespace": namespace}, "spec": map[string]any{"owner": "test", "purpose": "content lifecycle test", "riskClass": "minimal", "role": "deployer", "contentLogging": "encrypted-full"}}}
		if err := direct.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		wait("key finalizer", func() bool {
			return direct.Get(ctx, client.ObjectKeyFromObject(obj), obj) == nil && slices.Contains(obj.GetFinalizers(), Finalizer)
		})
		sys := contentlog.System{UID: string(obj.GetUID()), Tenant: namespace, Name: obj.GetName(), Mode: "encrypted-full", Retention: 24 * time.Hour}
		if err := store.Write(ctx, sys, "pre", "allow", []byte(`{"text":"lifecycle fixture"}`)); err != nil {
			t.Fatal(err)
		}
		rec := record{system: sys}
		if err := pool.QueryRow(ctx, "SELECT k.key_name,l.payload FROM content_log_keys k JOIN content_logs l USING(system_uid) WHERE k.system_uid=$1", sys.UID).Scan(&rec.key, &rec.cipher); err != nil {
			t.Fatal(err)
		}
		if _, err := bao.Decrypt(ctx, rec.key, rec.cipher); err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
		return obj, rec
	}
	prefix := fmt.Sprintf("guardrails-s3-%d", time.Now().UnixNano())
	var namespaces []*corev1.Namespace
	for _, tier := range []string{"prod", "nonprod"} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "-" + tier}}
		if err := direct.Create(ctx, ns); err != nil {
			t.Fatal(err)
		}
		namespaces = append(namespaces, ns)
	}
	t.Cleanup(func() {
		transport.down.Store(false)
		for _, ns := range namespaces {
			_ = direct.Delete(context.Background(), ns)
		}
	})
	obj, first := create(namespaces[0].Name)
	transport.down.Store(true)
	if err := direct.Delete(ctx, obj); err != nil {
		t.Fatal(err)
	}
	wait("persistent deletion fence", func() bool {
		var destroyed bool
		return pool.QueryRow(ctx, "SELECT destroyed FROM content_log_keys WHERE system_uid=$1", first.system.UID).Scan(&destroyed) == nil && destroyed
	})
	if err := direct.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil || !slices.Contains(obj.GetFinalizers(), Finalizer) || obj.GetDeletionTimestamp() == nil {
		t.Fatalf("outage did not retain deleting object: %v", err)
	}
	if err := store.Write(ctx, first.system, "post", "allow", []byte(`{}`)); err == nil {
		t.Fatal("deleting UID accepted content")
	}
	transport.down.Store(false)
	wait("system deletion after transit recovery", func() bool { return apierrors.IsNotFound(direct.Get(ctx, client.ObjectKeyFromObject(obj), obj)) })
	replacement, _ := create(namespaces[0].Name)
	if replacement.GetUID() == obj.GetUID() {
		t.Fatal("reused system UID")
	}
	_, _ = create(namespaces[1].Name)
	for _, ns := range namespaces {
		if err := direct.Delete(ctx, ns); err != nil {
			t.Fatal(err)
		}
	}
	for _, ns := range namespaces {
		wait("namespace cascade", func() bool {
			return apierrors.IsNotFound(direct.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{}))
		})
	}
	for _, rec := range records {
		if _, err := bao.Decrypt(ctx, rec.key, rec.cipher); err == nil {
			t.Fatal("copied ciphertext readable after cascade")
		}
		if err := store.Write(ctx, rec.system, "post", "allow", []byte(`{}`)); err == nil {
			t.Fatal("deleted UID recreated a key")
		}
		if err := store.Destroy(ctx, rec.system.UID); err != nil {
			t.Fatal("non-idempotent destruction", err)
		}
	}
	t.Logf("S3: %d systems across 2 tiers; outage finalizer retained; recovery/cascade <=60s; copied ciphertext readable=0; deleted UID writes=0", len(records))
}
