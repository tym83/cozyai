package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type ExportPage struct {
	Events []any           `json:"events"`
	Next   store.Watermark `json:"next"`
}

func (s *Service) Export(ctx context.Context, consumer string, stream store.ExportStream, limit int, now time.Time) (ExportPage, error) {
	w, err := s.Store.GetWatermark(ctx, consumer, stream)
	out := ExportPage{Events: []any{}, Next: w}
	if err != nil {
		return out, err
	}
	before := now.Add(-time.Minute)
	switch stream {
	case store.StreamIntervals:
		rows, next, err := s.Store.ListIntervalsAfter(ctx, w, before, limit)
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			iv := r.IntervalUsage
			end := iv.CheckpointAt
			if iv.End != nil {
				end = *iv.End
			}
			c, err := s.cost(ctx, iv, end)
			if err != nil {
				return out, err
			}
			if !iv.Billable {
				c.Amount.SetInt64(0)
			}
			iv.Pricing = &usage.Pricing{RateCard: c.Card.Name, Currency: c.Currency, Amount: rating.Format(c.Amount)}
			out.Events = append(out.Events, usage.NewIntervalEvent("cozyai/meter", iv, r.UpdatedAt))
		}
		out.Next = next
	case store.StreamTokens:
		rows, next, err := s.Store.ListTokenUsageAfter(ctx, w, before, limit)
		if err != nil {
			return out, err
		}
		b, err := s.Config.Rates(ctx)
		if err != nil {
			return out, err
		}
		for _, u := range rows {
			p, err := s.Config.Policy(ctx, u.Tenant)
			if err != nil {
				return out, err
			}
			c, err := b.TokenCost(SeriesOf(p), u)
			if err != nil {
				return out, err
			}
			if u.StatusCode >= 400 || u.Uncertain {
				c.Amount.SetInt64(0)
			}
			u.Pricing = &usage.Pricing{RateCard: c.Card.Name, Currency: c.Currency, Amount: rating.Format(c.Amount)}
			out.Events = append(out.Events, usage.NewTokensEvent("cozyai/meter", u))
		}
		out.Next = next
	default:
		return out, fmt.Errorf("unknown export stream")
	}
	return out, nil
}

// Deliver exports CloudEvents in structured mode, at least once. The watermark
// advances only after every event was accepted; sinks deduplicate by event id.
func (s *Service) Deliver(ctx context.Context, consumer, endpoint, token string, stream store.ExportStream) error {
	page, err := s.Export(ctx, consumer, stream, 500, time.Now())
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, event := range page.Events {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/cloudevents+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("CloudEvents sink status %d", resp.StatusCode)
		}
	}
	if len(page.Events) == 0 {
		return nil
	}
	return s.Store.AdvanceWatermark(ctx, consumer, stream, page.Next)
}

// AEPRow matches aep/internal/cost.Row. JSON numbers retain exact decimal text
// here; conversion to float64 happens only inside the existing AEP consumer.
type AEPRow struct {
	Organization string            `json:"organization"`
	Tier         string            `json:"tier"`
	Project      string            `json:"project"`
	Service      string            `json:"service"`
	ResourceID   string            `json:"resourceId"`
	ResourceName string            `json:"resourceName"`
	Category     string            `json:"category"`
	Currency     string            `json:"currency"`
	RateCard     string            `json:"rateCard"`
	Unallocated  bool              `json:"unallocated"`
	Tags         map[string]string `json:"tags"`
	Cost         json.Number       `json:"cost"`
}

func AEPFeed(r Report) []AEPRow {
	out := []AEPRow{}
	for _, line := range r.Lines {
		a := line.Attribution
		org := a.Org
		if org == "" {
			org = a.Tenant
		}
		tags := map[string]string{"ai.aenix.io/product": line.Product}
		if a.Provider != "" {
			tags["ai.aenix.io/provider"] = a.Provider
			tags["ai.aenix.io/model"] = a.Model
		}
		if line.Uncertain {
			tags["ai.aenix.io/accounting-state"] = "uncertain"
			if line.ReservedCost != nil {
				tags["ai.aenix.io/reserved-cost"] = line.ReservedCost.Amount
			}
		}
		out = append(out, AEPRow{Organization: org, Tier: a.Tier, Project: a.Project, Service: a.Component, ResourceID: line.ID, ResourceName: line.ID, Category: "AI", Currency: line.Pricing.Currency, RateCard: line.Pricing.RateCard, Unallocated: a.Component == "", Tags: tags, Cost: json.Number(line.Pricing.Amount)})
	}
	return out
}

type Consumption struct {
	Quantity     json.Number       `json:"quantity"`
	ResourceType string            `json:"resourceType"`
	Metadata     map[string]string `json:"metadata"`
}
type Consumer struct {
	Workload     string        `json:"workload"`
	Tenant       string        `json:"tenant"`
	Start        time.Time     `json:"startTimestamp"`
	End          time.Time     `json:"endTimestamp"`
	Kind         string        `json:"kind"`
	Type         string        `json:"type"`
	Consumptions []Consumption `json:"consumptions"`
}
type UsageReport struct {
	APIVersion string         `json:"apiVersion"`
	Kind       string         `json:"kind"`
	Query      map[string]any `json:"query"`
	Report     struct {
		Consumers []Consumer `json:"consumers"`
		Warnings  []string   `json:"warnings"`
		Errors    []string   `json:"errors"`
	} `json:"report"`
}

// UsageReportView uses the billing-distro envelope. AI monetary consumption is
// explicitly named rather than pretending that a currency amount is GPU-hours.
func UsageReportView(r Report) UsageReport {
	out := UsageReport{APIVersion: "billing.aenix.io/v1alpha1", Kind: "UsageReport", Query: map[string]any{"tenant": r.Tenant, "startTimestamp": r.Start, "endTimestamp": r.End, "includeSubTenants": false}}
	out.Report.Consumers = []Consumer{}
	out.Report.Warnings = []string{}
	out.Report.Errors = []string{}
	for _, line := range r.Lines {
		out.Report.Consumers = append(out.Report.Consumers, Consumer{Workload: line.ID, Tenant: r.Tenant, Start: r.Start, End: r.End, Kind: "cozyai", Type: line.Product, Consumptions: []Consumption{{Quantity: json.Number(line.Pricing.Amount), ResourceType: "AICharge", Metadata: map[string]string{"currency": line.Pricing.Currency, "rateCard": line.Pricing.RateCard, "product": line.Product}}}})
	}
	return out
}
