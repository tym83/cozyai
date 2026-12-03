package rating

import (
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func TestExternalPricesAndImmutableQuote(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cached, written := ai.Price("0.2"), ai.Price("2.5")
	tp := ai.TokenPrice{InputPerMillion: "2", OutputPerMillion: "6", CachedInputPerMillion: &cached, CacheWriteInputPerMillion: &written}
	cards := []ai.RateCard{{ObjectMeta: metav1.ObjectMeta{Name: "bank-v1"}, Spec: ai.RateCardSpec{Series: "bank", Currency: "USD", EffectiveFrom: metav1.NewTime(at), Tokens: map[string]ai.TokenPrice{"same": {InputPerMillion: "100", OutputPerMillion: "100"}}, ExternalTokens: ai.ExternalTokenPrices{Azure: map[string]ai.TokenPrice{"same": tp}, Bedrock: map[string]ai.TokenPrice{"same": tp}}}}}
	b, err := NewBook(cards)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"azure", "bedrock"} {
		u := usage.TokenUsage{RequestID: "r", Attribution: usage.Attribution{Tenant: "bank", Model: "same", Provider: provider}, Endpoint: "external/" + provider, InputTokens: 1000, CachedInputTokens: 200, CacheWriteInputTokens: 100, OutputTokens: 50, StartedAt: at, FinishedAt: at.Add(time.Second), StatusCode: 200, RateCardSeries: "bank"}
		c, err := b.TokenCost("default", u)
		if err != nil {
			t.Fatal(err)
		}
		if Format(c.Amount) != "0.001990000" {
			t.Fatalf("%s: %s", provider, Format(c.Amount))
		}
		u.RatedCost = &usage.Pricing{RateCard: c.Card.Name, Currency: c.Currency, Amount: Format(c.Amount)}
		empty, _ := NewBook(nil)
		c, err = empty.TokenCost("changed-series", u)
		if err != nil || Format(c.Amount) != "0.001990000" {
			t.Fatalf("immutable quote: %+v %v", c, err)
		}
		u.Uncertain, u.Estimated = true, true
		c, err = empty.TokenCost("bank", u)
		if err != nil || c.Amount.Sign() != 0 {
			t.Fatalf("uncertain call invoiced: %+v %v", c, err)
		}
	}
	u := usage.TokenUsage{Attribution: usage.Attribution{Model: "same", Provider: "azure"}, InputTokens: 1, StartedAt: at}
	if _, err := b.TokenCost("other-tenant", u); err == nil {
		t.Fatal("tenant series isolation")
	}
	u.Model = "missing"
	if _, err := b.TokenCost("bank", u); err == nil {
		t.Fatal("missing external price")
	}
	u.Model = "same"
	u.CachedInputTokens = 2
	if _, err := b.TokenCost("bank", u); err == nil {
		t.Fatal("invalid cache counts")
	}
}
