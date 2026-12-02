package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/meter/memstore"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/pgtest"
	"github.com/tym83/cozyai/internal/usage"
	admission "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type configuration struct {
	book   *rating.Book
	policy *api.UsagePolicy
}

func (c configuration) Rates(context.Context) (*rating.Book, error) { return c.book, nil }
func (c configuration) Policy(context.Context, string) (*api.UsagePolicy, error) {
	return c.policy, nil
}
func config(t *testing.T) configuration {
	t.Helper()
	b, err := rating.NewBook([]api.RateCard{
		{ObjectMeta: metav1.ObjectMeta{Name: "v1"}, Spec: api.RateCardSpec{Currency: "USD", EffectiveFrom: metav1.NewTime(epoch), GPU: map[string]api.GPUPrice{"h100": {OnDemandPerSecond: "0.01"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "v2"}, Spec: api.RateCardSpec{Currency: "USD", EffectiveFrom: metav1.NewTime(epoch.Add(time.Minute)), GPU: map[string]api.GPUPrice{"h100": {OnDemandPerSecond: "0.02"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return configuration{b, &api.UsagePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant"}, Spec: api.UsagePolicySpec{Currency: "USD", Prepaid: true, Hysteresis: "5"}}}
}
func interval() usage.IntervalUsage {
	end := epoch.Add(2 * time.Minute)
	return usage.IntervalUsage{IntervalID: "uid/0", ObjectUID: "uid", Sequence: 1, Product: usage.ProductGPUPod, Attribution: usage.Attribution{Tenant: "tenant"}, WorkloadCluster: "cluster", Namespace: "work", ObjectKind: "Pod", ObjectName: "gpu", GPUClass: "h100", GPUCount: 1, CapacityClass: usage.CapacityOnDemand, Start: epoch, End: &end, EndSource: usage.EndPodDeleted, CheckpointAt: end, Billable: true}
}
func exerciseAccounting(t *testing.T, db store.MeterStore) {
	t.Helper()
	ctx := t.Context()
	s := &Service{Store: db, Config: config(t)}
	iv := interval()
	for range 3 {
		if _, err := db.UpsertInterval(ctx, iv); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := s.Settle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	balance, err := db.Get(ctx, "tenant")
	if err != nil || balance.Balance != "-1.800000000" {
		t.Fatalf("balance %+v: %v", balance, err)
	}
	report, err := s.Report(ctx, "tenant", epoch, epoch.Add(time.Hour))
	if err != nil || report.Total != "1.800000000" {
		t.Fatalf("report %+v: %v", report, err)
	}
	data, _ := json.Marshal(report)
	if err = db.ClosePeriod(ctx, store.ClosedPeriod{Tenant: "tenant", Start: epoch, End: epoch.Add(time.Hour), Report: data}); err != nil {
		t.Fatal(err)
	}
	late := iv
	late.IntervalID = "late/0"
	late.ObjectUID = "late"
	if _, err = db.UpsertInterval(ctx, late); err != nil {
		t.Fatal(err)
	}
	if err = s.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	frozen, err := s.Report(ctx, "tenant", epoch, epoch.Add(time.Hour))
	if err != nil || frozen.Total != report.Total {
		t.Fatalf("closed report changed: %+v %v", frozen, err)
	}
	ledger, err := db.ListUpdates(ctx, "tenant", epoch, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	adjustments := 0
	for _, u := range ledger {
		if u.Kind == store.BalanceAdjustment {
			adjustments++
		}
	}
	if adjustments != 1 {
		t.Fatalf("want one late adjustment, got %d", adjustments)
	}
}
func TestAccounting(t *testing.T) { exerciseAccounting(t, memstore.New(nil)) }
func TestAccountingPostgres(t *testing.T) {
	exerciseAccounting(t, &store.PGMeter{Pool: pgtest.Pool(t)})
}

type authFunc func(*http.Request) (Principal, error)

func (f authFunc) Authenticate(r *http.Request) (Principal, error) { return f(r) }
func TestHTTPIngestIsolationAndTopup(t *testing.T) {
	db := memstore.New(nil)
	s := &Service{Store: db, Config: config(t)}
	principal := Principal{Cluster: "cluster", Tenant: "tenant"}
	h := &HTTP{Service: s, Auth: authFunc(func(*http.Request) (Principal, error) { return principal, nil })}
	call := func(path string, v any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(v)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, bytes.NewReader(data)))
		return w
	}
	iv := interval()
	if w := call("/internal/meter/v1/intervals", []usage.IntervalUsage{iv}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	iv.Tenant = "other"
	if w := call("/internal/meter/v1/intervals", []usage.IntervalUsage{iv}); w.Code != 403 {
		t.Fatal(w.Code)
	}
	principal = Principal{Billing: true}
	u := store.BalanceUpdate{IdempotencyKey: "invoice-1", Tenant: "tenant", Kind: store.BalanceTopUp, Amount: "10", Currency: "USD", Source: "external"}
	for range 2 {
		if w := call("/v1/billing/balance-updates", u); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	u.Amount = "20"
	if w := call("/v1/billing/balance-updates", u); w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestEnforceSuspendResumeGitOps(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	cfg := config(t)
	p := cfg.policy.DeepCopy()
	p.Annotations = map[string]string{"ai.aenix.io/managed-by": "gitops"}
	pod := &api.GPUPod{ObjectMeta: metav1.ObjectMeta{Name: "gpu", Namespace: "tenant", Annotations: map[string]string{"ai.aenix.io/managed-by": "gitops"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(p).WithObjects(p, pod).Build()
	k := &Kubernetes{Client: c}
	s := &Service{Store: memstore.New(nil), Config: cfg}
	if err := s.Enforce(ctx, k, epoch); err != nil {
		t.Fatal(err)
	}
	var current api.GPUPod
	if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant", Name: "gpu"}, &current); err != nil {
		t.Fatal(err)
	}
	if current.Annotations[api.AnnotationUsageSuspended] != "Suspended" || current.Spec.Suspended {
		t.Fatal("wrong suspension ownership", current)
	}
	for i, balance := range []string{"4", "2"} {
		_, err := s.Store.Apply(ctx, store.BalanceUpdate{IdempotencyKey: balance, Tenant: "tenant", Kind: store.BalanceTopUp, Amount: store.Decimal(balance), Currency: "USD", Source: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Enforce(ctx, k, epoch.Add(time.Duration(i+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		state, _ := s.Store.GetTenantState(ctx, "tenant")
		want := "Suspended"
		if i == 1 {
			want = "OK"
		}
		if state.State != want {
			t.Fatalf("%s != %s", state.State, want)
		}
	}
}
func TestWebhookMinBalanceAndMetadataUpdate(t *testing.T) {
	s := &Service{Store: memstore.New(nil), Config: config(t)}
	h := Webhook{Service: s}
	raw := []byte(`{"spec":{"gpu":{"class":"h100","count":1}}}`)
	for _, update := range []bool{false, true} {
		request := &admission.AdmissionRequest{UID: "req", Namespace: "tenant", Kind: metav1.GroupVersionKind{Kind: "GPUPod"}, Operation: admission.Create, Object: runtime.RawExtension{Raw: raw}}
		if update {
			request.Operation = admission.Update
			request.OldObject = runtime.RawExtension{Raw: raw}
		}
		data, _ := json.Marshal(admission.AdmissionReview{Request: request})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(data)))
		var result admission.AdmissionReview
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Response.Allowed != update {
			t.Fatal(w.Body.String())
		}
	}
}

type lifetimes []Lifetime

func (l lifetimes) Lifetimes(context.Context, string, time.Time, time.Time) ([]Lifetime, error) {
	return l, nil
}
func TestReconcileDrift(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared", true: "dedicated"}[dedicated], func(t *testing.T) {
			db := memstore.New(nil)
			s := &Service{Store: db}
			iv := interval()
			if _, err := db.UpsertInterval(t.Context(), iv); err != nil {
				t.Fatal(err)
			}
			report, err := s.Reconcile(t.Context(), lifetimes{{UID: "uid", Start: epoch, End: iv.End.Add(2 * time.Second), Dedicated: dedicated}}, "cluster", epoch, epoch.Add(time.Hour))
			if err != nil || !report.Alert || report.Compared != 1 {
				t.Fatal(report, err)
			}
		})
	}
}

func TestExportTotalsMatchReport(t *testing.T) {
	s := &Service{Store: memstore.New(func() time.Time { return epoch }), Config: config(t)}
	if _, err := s.Store.UpsertInterval(t.Context(), interval()); err != nil {
		t.Fatal(err)
	}
	report, err := s.Report(t.Context(), "tenant", epoch, epoch.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rows := AEPFeed(report)
	view := UsageReportView(report)
	if len(rows) != 1 || len(view.Report.Consumers) != 1 || rows[0].Cost.String() != report.Total || view.Report.Consumers[0].Consumptions[0].Quantity.String() != report.Total {
		t.Fatal(rows, view)
	}
	page, err := s.Export(t.Context(), "test", store.StreamIntervals, 100, epoch.Add(time.Hour))
	if err != nil || len(page.Events) != 1 {
		t.Fatal(page, err)
	}
	event, ok := page.Events[0].(usage.Event[usage.IntervalUsage])
	if !ok || event.Data.Pricing.Amount != report.Total {
		t.Fatal(event)
	}
}
func TestBillingSnapshotPostgres(t *testing.T) {
	db := &store.PGMeter{Pool: pgtest.Pool(t)}
	ctx := t.Context()
	iv := interval()
	if _, err := db.UpsertInterval(ctx, iv); err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: db, Config: config(t)}
	before, _, err := s.Available(ctx, "tenant", *iv.End)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	after, _, err := s.Available(ctx, "tenant", *iv.End)
	if err != nil || before.Cmp(after) != 0 {
		t.Fatal(before, after, err)
	}
	foreign := iv
	foreign.Tenant = "other"
	foreign.Sequence++
	if _, err = db.UpsertInterval(ctx, foreign); err != store.ErrConflict {
		t.Fatalf("foreign upsert got %v", err)
	}
}
