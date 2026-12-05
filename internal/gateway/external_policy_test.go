package gateway

import (
	"context"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"reflect"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

type providerHistory struct{ scopes [][]string }

func (*providerHistory) ListByKey(context.Context, string, time.Time) ([]usage.TokenUsage, error) {
	return nil, nil
}
func (h *providerHistory) ExternalSpend(_ context.Context, scope []string, _, _ string, _ time.Time) (string, error) {
	h.scopes = append(h.scopes, scope)
	return "0.5", nil
}
func TestOrganizationProviderLimits(t *testing.T) {
	for _, provider := range []string{"azure", "bedrock"} {
		t.Run(provider, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = ai.AddToScheme(scheme)
			root := &ai.UsagePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-bank"}, Spec: ai.UsagePolicySpec{Organization: "bank", Currency: "USD", ExternalProviderBudgets: ai.ExternalProviderBudgets{Azure: &ai.Budget{Amount: "2", Period: "day"}, Bedrock: &ai.Budget{Amount: "3", Period: "month"}}}}
			child := root.DeepCopy()
			child.Namespace = "tenant-bank-prod"
			child.Spec.ExternalProviderBudgets = ai.ExternalProviderBudgets{}
			card := &ai.RateCard{ObjectMeta: metav1.ObjectMeta{Name: "card"}, Spec: ai.RateCardSpec{Currency: "USD", EffectiveFrom: metav1.NewTime(time.Now().Add(-time.Hour)), ExternalTokens: ai.ExternalTokenPrices{Azure: map[string]ai.TokenPrice{"m": {InputPerMillion: "1", OutputPerMillion: "2"}}, Bedrock: map[string]ai.TokenPrice{"m": {InputPerMillion: "1", OutputPerMillion: "2"}}}}}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(root, child, card).Build()
			h := &providerHistory{}
			p := &Policy{Client: cl, History: h}
			k := store.APIKey{ID: "key", Tenant: child.Namespace, Org: "forged"}
			ls, price, org, err := p.ExternalLimits(t.Context(), k, provider, "m")
			if err != nil {
				t.Fatal(err)
			}
			if org != "bank" || len(ls) != 3 || ls[0].Entity != "k:key" || ls[1].Entity != "t:tenant-bank-prod" || ls[2].Entity != "external:tenant-bank:"+provider || ls[2].Spent != 500000000 {
				t.Fatalf("limits %+v org %s", ls, org)
			}
			for _, l := range ls {
				if !l.RequireShared {
					t.Fatal("local fallback enabled")
				}
			}
			if !reflect.DeepEqual(h.scopes[0], []string{"tenant-bank", "tenant-bank-prod", "tenant-bank-nonprod"}) {
				t.Fatal(h.scopes)
			}
			n, err := price.Cost(100, 10, 0)
			if err != nil || n != 120000 {
				t.Fatalf("price %d %v", n, err)
			}
			if _, _, _, err = p.ExternalLimits(t.Context(), k, provider, "unpriced"); err == nil {
				t.Fatal("unpriced accepted")
			}
			child.Spec.Organization = "other"
			if err = cl.Update(t.Context(), child); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err = p.ExternalLimits(t.Context(), k, provider, "m"); err == nil {
				t.Fatal("invalid organization scope")
			}
		})
	}
}
