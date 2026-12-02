package gateway

import (
	"context"
	"testing"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGatewayMeterPricingParity(t *testing.T) {
	at := time.Now()
	cached := ai.Price("0.031415926")
	card := ai.RateCard{ObjectMeta: metav1.ObjectMeta{Name: "tenant-rate"}, Spec: ai.RateCardSpec{Series: "enterprise", EffectiveFrom: metav1.NewTime(at.Add(-time.Hour)), BatchDiscountPercent: 37, Tokens: map[string]ai.TokenPrice{"m": {InputPerMillion: "0.123456789", OutputPerMillion: "0.987654321", CachedInputPerMillion: &cached}}}}
	book, err := rating.NewBook([]ai.RateCard{card})
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	policy := &ai.UsagePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant", Annotations: map[string]string{rating.AnnotationRateCardSeries: "enterprise"}}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&card, policy).Build()
	for _, batch := range []bool{false, true} {
		u := usage.TokenUsage{Attribution: usage.Attribution{Model: "m"}, StartedAt: at, InputTokens: 137, OutputTokens: 71, CachedInputTokens: 59, Batch: batch}
		meterCost, err := book.TokenCost(rating.SeriesOf(policy), u)
		if err != nil {
			t.Fatal(err)
		}
		amount := store.Decimal("1")
		failed := u
		failed.StatusCode = 500
		p := Policy{Client: cl, History: history{u, failed}}
		ls, price, err := p.For(context.Background(), store.APIKey{ID: "key", Tenant: "tenant", Budget: &amount}, "m")
		if err != nil {
			t.Fatal(err)
		}
		if ls[0].Spent != rating.Nano(meterCost.Amount).Int64() {
			t.Fatalf("history %d ledger %s", ls[0].Spent, rating.Format(meterCost.Amount))
		}
		if !batch {
			n, err := price.Cost(u.InputTokens, u.OutputTokens, u.CachedInputTokens)
			if err != nil || n != rating.Nano(meterCost.Amount).Int64() {
				t.Fatalf("gateway %d ledger %s: %v", n, rating.Format(meterCost.Amount), err)
			}
		}
	}
}
