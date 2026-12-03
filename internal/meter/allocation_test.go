package meter

import (
	"encoding/json"
	"github.com/tym83/cozyai/internal/meter/memstore"
	"github.com/tym83/cozyai/internal/usage"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestAllocationConservesCapacityCharge(t *testing.T) {
	db := memstore.New(nil)
	s := &Service{Store: db}
	iv := interval()
	iv.Tenant = "tenant-bank-prod"
	iv.Project = "risk"
	iv.AISystem = "credit"
	iv.Product = usage.ProductInferenceEndpoint
	iv.ObjectKind = "InferenceEndpoint"
	if _, err := db.UpsertInterval(t.Context(), iv); err != nil {
		t.Fatal(err)
	}
	other := iv
	other.IntervalID = "other/0"
	other.Tenant = "tenant-other-prod"
	if _, err := db.UpsertInterval(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	q := AllocationRequest{Organization: "bank", Tier: "prod", Cluster: "cluster", GPUClass: "h100", ResourceID: "apps/gpu", Amount: "1.000000001", Currency: "USD", RateCard: "aep-v1", CapacityGPUSeconds: "240", From: epoch, To: epoch.Add(2 * time.Minute)}
	rows, err := s.Allocation(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Cost != "0.500000000" || rows[1].Cost != "0.500000001" || !rows[1].Unallocated || rows[0].Tags["ai.aenix.io/aisystem"] != "credit" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	sum := new(big.Rat)
	for _, r := range rows {
		v, _ := new(big.Rat).SetString(string(r.Cost))
		sum.Add(sum, v)
	}
	want, _ := new(big.Rat).SetString(q.Amount)
	if sum.Cmp(want) != 0 {
		t.Fatal("money lost")
	}
	q.CapacityGPUSeconds = "60"
	if _, err = s.Allocation(t.Context(), q); err == nil {
		t.Fatal("overcapacity accepted")
	}
	q.CapacityGPUSeconds = "240"
	q.Organization = "empty"
	rows, err = s.Allocation(t.Context(), q)
	if err != nil || len(rows) != 1 || !rows[0].Unallocated || rows[0].Cost != json.Number(q.Amount) {
		t.Fatalf("idle allocation: %+v %v", rows, err)
	}
}
func TestAllocationHTTP(t *testing.T) {
	q := url.Values{"organization": {"bank"}, "tier": {"prod"}, "cluster": {"apps"}, "gpuClass": {"h100"}, "resourceId": {"apps/gpu"}, "amount": {"2"}, "currency": {"USD"}, "rateCard": {"aep"}, "capacityGPUSeconds": {"3600"}, "from": {epoch.Format(time.RFC3339)}, "to": {epoch.Add(time.Hour).Format(time.RFC3339)}}
	for _, test := range []struct {
		principal Principal
		want      int
	}{{Principal{Internal: true}, 200}, {Principal{Billing: true}, 200}, {Principal{}, 403}} {
		h := &HTTP{Service: &Service{Store: memstore.New(nil)}, Auth: allocationAuth{test.principal}}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/usage/allocation?"+q.Encode(), nil))
		if w.Code != test.want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
	}
}

type allocationAuth struct{ p Principal }

func (a allocationAuth) Authenticate(*http.Request) (Principal, error) { return a.p, nil }
