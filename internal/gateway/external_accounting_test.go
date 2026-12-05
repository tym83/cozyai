package gateway

import (
	"context"
	"crypto/fips140"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/agents"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type externalJournal struct {
	events []usage.TokenUsage
	fail   bool
}

func (j *externalJournal) Append(e usage.TokenUsage) error {
	if j.fail {
		return errors.New("disk unavailable")
	}
	if err := e.Validate(); err != nil {
		return err
	}
	j.events = append(j.events, e)
	return nil
}

type externalAudit struct{}

func (externalAudit) Record(context.Context, agents.Event) error { return nil }

type externalGuard func(context.Context, guardrails.Request) (guardrails.Decision, error)

func (f externalGuard) Check(ctx context.Context, r guardrails.Request) (guardrails.Decision, error) {
	return f(ctx, r)
}

func TestExternalAccountingDispatch(t *testing.T) {
	const azure = `{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":200,"cache_write_tokens":100}}}`
	const bedrock = `{"output":{"message":{"content":[{"text":"safe"}]}},"usage":{"inputTokens":700,"outputTokens":50,"cacheReadInputTokens":200,"cacheWriteInputTokens":100}}`
	for _, tc := range []struct {
		name, provider, body, block                                                              string
		upstream, want, calls, events                                                            int
		uncertain, noPrice, noRedis, journalFail, noAccounting, fallback, exhausted, badCurrency bool
	}{
		{name: "currency mismatch", provider: "azure", body: azure, upstream: 200, want: 503, badCurrency: true},
		{name: "usage exceeds request bounds", provider: "azure", body: `{"usage":{"prompt_tokens":1000,"completion_tokens":2049}}`, upstream: 200, want: 503, calls: 1, events: 1, uncertain: true},
		{name: "provider exhausted", provider: "azure", body: azure, upstream: 200, want: 402, exhausted: true},
		{name: "known rejection fallback", provider: "azure", body: azure, upstream: 429, want: 200, calls: 2, events: 1, fallback: true},
		{name: "azure", provider: "azure", body: azure, upstream: 200, want: 200, calls: 1, events: 1},
		{name: "bedrock cache accounting", provider: "bedrock", body: bedrock, upstream: 200, want: 200, calls: 1, events: 1},
		{name: "result DLP still charges", provider: "azure", body: azure, block: "agent_result", upstream: 200, want: 403, calls: 1, events: 1},
		{name: "egress DLP no charge", provider: "azure", body: azure, block: "external_egress", upstream: 200, want: 403},
		{name: "missing usage hold", provider: "azure", body: `{"choices":[]}`, upstream: 200, want: 503, calls: 1, events: 1, uncertain: true},
		{name: "malformed response hold", provider: "azure", body: `{`, upstream: 200, want: 503, calls: 1, events: 1, uncertain: true},
		{name: "server failure hold", provider: "azure", body: `{}`, upstream: 503, want: 503, calls: 1, events: 1, uncertain: true},
		{name: "known rate rejection", provider: "azure", body: `{}`, upstream: 429, want: 503, calls: 1},
		{name: "missing price", provider: "azure", body: azure, upstream: 200, want: 503, noPrice: true},
		{name: "shared admission outage", provider: "azure", body: azure, upstream: 200, want: 503, noRedis: true},
		{name: "journal failure drains replica", provider: "azure", body: azure, upstream: 200, want: 503, calls: 1, journalFail: true},
		{name: "accounting mandatory", provider: "azure", body: azure, upstream: 200, want: 503, noAccounting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				if tc.fallback && calls > 1 {
					w.WriteHeader(200)
				} else {
					w.WriteHeader(tc.upstream)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer upstream.Close()
			scheme := runtime.NewScheme()
			_ = ai.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			cached, written := ai.Price("0.2"), ai.Price("2.5")
			price := ai.TokenPrice{InputPerMillion: "2", OutputPerMillion: "6", CachedInputPerMillion: &cached, CacheWriteInputPerMillion: &written}
			card := &ai.RateCard{ObjectMeta: metav1.ObjectMeta{Name: "v1"}, Spec: ai.RateCardSpec{Currency: "USD", EffectiveFrom: metav1.NewTime(time.Now().Add(-time.Hour)), ExternalTokens: ai.ExternalTokenPrices{Azure: map[string]ai.TokenPrice{"m": price}, Bedrock: map[string]ai.TokenPrice{"m": price}}}}
			if tc.badCurrency {
				card.Spec.Currency = "EUR"
			}
			if tc.noPrice {
				card.Spec.ExternalTokens = ai.ExternalTokenPrices{}
			}
			policy := &ai.UsagePolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-bank"}, Spec: ai.UsagePolicySpec{Currency: "USD"}}
			if tc.exhausted {
				policy.Spec.ExternalProviderBudgets.Azure = &ai.Budget{Amount: "0", Period: "month"}
			}
			route := ai.AgentModelRoute{Provider: tc.provider, Model: "m", URL: upstream.URL, AllowedClassifications: []ai.DataClassification{"internal"}}
			route.Credential.Name = "provider"
			route.Credential.Key = "token"
			agent := &ai.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Name: "analyst", Namespace: policy.Namespace}, Spec: ai.AgentPolicySpec{Classification: "internal", RequestsPerMinute: 100, Bindings: []ai.AgentBinding{{KeyID: "key"}}, Routes: []ai.AgentModelRoute{route}}}
			if tc.uncertain || tc.fallback {
				agent.Spec.Routes = append(agent.Spec.Routes, route)
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "provider", Namespace: policy.Namespace}, Data: map[string][]byte{"token": []byte("test")}}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(card, policy, agent, secret).Build()
			rd := externalAccountingRedis(t)
			defer rd.Close()
			lm := &limits.Manager{Redis: rd, Replica: "test"}
			if tc.noRedis {
				lm.Redis = nil
			}
			journal := &externalJournal{fail: tc.journalFail}
			s := &Server{Policy: &Policy{Client: cl, History: &providerHistory{}}, Limits: lm, Journal: journal, Replica: "test"}
			ag := &agents.Service{Reader: cl, Models: agents.HTTPModels{Reader: cl, Client: upstream.Client()}, Accounting: s.ExternalAccounting(), Audit: externalAudit{}, Limits: agents.RedisLimiter{Client: rd}, Guard: externalGuard(func(_ context.Context, r guardrails.Request) (guardrails.Decision, error) {
				if r.Phase == tc.block {
					return guardrails.Decision{Action: "block"}, nil
				}
				return guardrails.Decision{Action: "allow"}, nil
			})}
			if tc.noAccounting {
				ag.Accounting = nil
			}
			req := httptest.NewRequest("POST", "/v1/agents/analyst/chat/completions", strings.NewReader(`{"input":"hello","classification":"internal"}`))
			w := httptest.NewRecorder()
			ag.Serve(w, req, store.APIKey{ID: "key", Tenant: policy.Namespace, AgentPolicy: "analyst", Org: "forged"})
			if w.Code != tc.want || calls != tc.calls || len(journal.events) != tc.events {
				t.Fatalf("status=%d calls=%d events=%d body=%s", w.Code, calls, len(journal.events), w.Body.String())
			}
			if tc.journalFail && s.Ready() {
				t.Fatal("journal failure did not drain replica")
			}
			if len(journal.events) > 0 {
				e := journal.events[0]
				if e.Provider != tc.provider || e.Org != policy.Namespace || e.RatedCost == nil || e.Uncertain != tc.uncertain {
					t.Fatalf("attribution %+v", e)
				}
				if !e.Uncertain && (e.InputTokens != 1000 || e.CachedInputTokens != 200 || e.CacheWriteInputTokens != 100 || e.RatedCost.Amount != "0.001990000") {
					t.Fatalf("usage %+v", e)
				}
			}
		})
	}
}

// DB 3 isolates this package from limits (DB 1) and agents (DB 0), which run
// concurrently in strict FIPS CI. Only the disposable test Valkey is used.
func externalAccountingRedis(t *testing.T) *redis.Client {
	t.Helper()
	if addr := os.Getenv("COZYAI_TEST_REDIS"); addr != "" {
		c := redis.NewClient(&redis.Options{Addr: addr, DB: 3})
		if err := c.FlushDB(t.Context()).Err(); err != nil {
			_ = c.Close()
			t.Fatal(err)
		}
		return c
	}
	if fips140.Enabled() {
		if os.Getenv("CI") != "" {
			t.Fatal("FIPS accounting CI requires COZYAI_TEST_REDIS")
		}
		t.Skip("strict FIPS accounting requires an isolated external Valkey")
	}
	return redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
}
