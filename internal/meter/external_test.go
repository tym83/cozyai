package meter

import (
	"github.com/tym83/cozyai/internal/meter/memstore"
	"github.com/tym83/cozyai/internal/usage"
	"testing"
	"time"
)

func TestExternalChargesAndAEPShowback(t *testing.T) {
	db := memstore.New(func() time.Time { return epoch })
	s := &Service{Store: db, Config: config(t)} // No external cards: persisted quote must suffice.
	u := usage.TokenUsage{RequestID: "external", Attribution: usage.Attribution{Tenant: "tenant", Org: "bank", Model: "model", Provider: "bedrock", Component: "analyst"}, Endpoint: "external/bedrock", Route: "chat.completions", InputTokens: 100, OutputTokens: 5, StartedAt: epoch, FinishedAt: epoch.Add(time.Second), StatusCode: 200, RateCardSeries: "old-series", RatedCost: &usage.Pricing{RateCard: "deleted-card", Currency: "USD", Amount: "0.012"}}
	hold := u
	hold.RequestID = "uncertain"
	hold.Estimated = true
	hold.Uncertain = true
	hold.StatusCode = 503
	for range 3 {
		db.InsertTokens(u, hold)
		if err := s.Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	balance, err := db.Get(t.Context(), "tenant")
	if err != nil || balance.Balance != "-0.012000000" {
		t.Fatalf("balance %+v %v", balance, err)
	}
	report, err := s.Report(t.Context(), "tenant", epoch, epoch.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if report.Total != "0.012000000" || len(report.Lines) != 2 {
		t.Fatalf("report %+v", report)
	}
	rows := AEPFeed(report)
	for _, r := range rows {
		if r.Category != "AI" || r.Organization != "bank" || r.Tags["ai.aenix.io/provider"] != "bedrock" || r.Tags["ai.aenix.io/model"] != "model" {
			t.Fatalf("row %+v", r)
		}
		if r.ResourceID == "uncertain" && (string(r.Cost) != "0.000000000" || r.Tags["ai.aenix.io/accounting-state"] != "uncertain" || r.Tags["ai.aenix.io/reserved-cost"] != "0.012") {
			t.Fatalf("hold invoiced %+v", r)
		}
	}
}
