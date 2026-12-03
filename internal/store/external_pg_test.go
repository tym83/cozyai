package store_test

import (
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/pgtest"
	"github.com/tym83/cozyai/internal/usage"
	"testing"
	"time"
)

func TestExternalUsagePostgresReplayAndSpend(t *testing.T) {
	pool := pgtest.Pool(t)
	db := store.NewPGUsageEvents(pool)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	u := usage.TokenUsage{RequestID: "external-one", Attribution: usage.Attribution{Tenant: "tenant-bank-prod", Org: "bank", KeyID: "key", Model: "m", Provider: "azure"}, Endpoint: "external/azure", Route: "chat.completions", InputTokens: 100, CachedInputTokens: 20, CacheWriteInputTokens: 10, OutputTokens: 5, StartedAt: at, FinishedAt: at.Add(time.Second), StatusCode: 200, RateCardSeries: "bank", RatedCost: &usage.Pricing{RateCard: "bank-v1", Currency: "USD", Amount: "0.012"}}
	hold := u
	hold.RequestID = "external-hold"
	hold.Uncertain = true
	hold.Estimated = true
	hold.StatusCode = 503
	for i := 0; i < 3; i++ {
		n, err := db.InsertBatch(t.Context(), []usage.TokenUsage{u, hold})
		want := 0
		if i == 0 {
			want = 2
		}
		if err != nil || n != want {
			t.Fatalf("insert %d: %d %v", i, n, err)
		}
	}
	sum, err := db.ExternalSpend(t.Context(), []string{"tenant-bank", "tenant-bank-prod", "tenant-bank-nonprod"}, "azure", "USD", at.Add(-12*time.Hour))
	if err != nil || sum != "0.024000000" {
		t.Fatalf("spend %s: %v", sum, err)
	}
	for _, scope := range []struct {
		tenants            []string
		provider, currency string
	}{{[]string{"other"}, "azure", "USD"}, {[]string{u.Tenant}, "bedrock", "USD"}, {[]string{u.Tenant}, "azure", "EUR"}} {
		sum, err = db.ExternalSpend(t.Context(), scope.tenants, scope.provider, scope.currency, at.Add(-12*time.Hour))
		if err != nil || (sum != "0" && sum != "0.000000000") {
			t.Fatalf("isolation %s %v", sum, err)
		}
	}
	events, _, err := db.ListAfter(t.Context(), store.Watermark{}, 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("events %d %v", len(events), err)
	}
	for _, e := range events {
		if e.Provider != "azure" || e.CacheWriteInputTokens != 10 || e.RatedCost == nil || e.RatedCost.Amount != "0.012" || e.RateCardSeries != "bank" {
			t.Fatalf("lost fields: %+v", e)
		}
	}
	history, err := db.ListByKey(t.Context(), "key", at.Add(-time.Hour))
	if err != nil || len(history) != 2 || history[0].RatedCost == nil {
		t.Fatalf("history %+v %v", history, err)
	}
	meter := &store.PGMeter{Pool: pool}
	listed, err := meter.ListTokenUsage(t.Context(), u.Tenant, at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil || len(listed) != 2 || listed[0].RatedCost == nil {
		t.Fatalf("meter %+v %v", listed, err)
	}
}
