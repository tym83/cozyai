package gateway

import (
	"context"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

type history []usage.TokenUsage

func (h history) ListByKey(context.Context, string, time.Time) ([]usage.TokenUsage, error) {
	return h, nil
}
func TestHistoricalBudgetAndUsagePolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	now := time.Now()
	old := &ai.RateCard{ObjectMeta: metav1.ObjectMeta{Name: "old"}, Spec: ai.RateCardSpec{EffectiveFrom: metav1.NewTime(now.Add(-2 * time.Hour)), Tokens: map[string]ai.TokenPrice{"model": {InputPerMillion: "1", OutputPerMillion: "2"}}, BatchDiscountPercent: 50}}
	recent := old.DeepCopy()
	recent.Name = "recent"
	recent.Spec.EffectiveFrom = metav1.NewTime(now.Add(-time.Hour))
	recent.Spec.Tokens["model"] = ai.TokenPrice{InputPerMillion: "10", OutputPerMillion: "20"}
	up := &ai.UsagePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"}, Spec: ai.UsagePolicySpec{Budget: &ai.Budget{Amount: "10", Period: "month"}}, Status: ai.UsagePolicyStatus{State: ai.UsageOK, Spent: "2"}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(old, recent, up).Build()
	p := &Policy{Client: cl, History: history{{Attribution: usage.Attribution{Model: "model"}, InputTokens: 1000, OutputTokens: 1000, Batch: true, StartedAt: now.Add(-90 * time.Minute)}}}
	amount := store.Decimal("5")
	ls, price, err := p.For(context.Background(), store.APIKey{ID: "key", Tenant: "tenant-a", Budget: &amount}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if ls[0].Spent != 1500000 || ls[1].Spent != 2000000000 || price.Input != "10" {
		t.Fatal(ls, price)
	}
	up.Status.State = ai.UsageBlocked
	if err = cl.Update(context.Background(), up); err != nil {
		t.Fatal(err)
	}
	if _, _, err = p.For(context.Background(), store.APIKey{ID: "key", Tenant: "tenant-a"}, "model"); err == nil {
		t.Fatal("blocked tenant admitted")
	}
}
