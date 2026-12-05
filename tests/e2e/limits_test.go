//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

func configuredLoad(t *testing.T, r *result, key string, config map[string]any) loadResult {
	t.Helper()
	raw := pythonJob(t, r, loadScript, config, key, 25*time.Minute)
	var result loadResult
	if json.Unmarshal(raw, &result) != nil {
		t.Fatal("invalid load Job JSON")
	}
	r.Measured["load"] = result
	return result
}

func distributedLimits(t *testing.T, r *result) {
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := k.AppsV1().Deployments("cozy-ai").Get(context.Background(), "cozyai-gateway", metav1.GetOptions{})
	if err != nil || deployment.Status.ReadyReplicas != 3 || deployment.Status.Replicas != 3 {
		t.Fatal("A6 requires exactly three ready gateway replicas and no rollout")
	}
	for _, mode := range []string{"rpm", "tpm", "budget"} {
		t.Run(mode, func(t *testing.T) {
			limits := map[string]any{"requestsPerMinute": 60, "tokensPerMinute": 10000, "maxConcurrency": 200}
			prompt := "Say hello."
			if mode == "tpm" {
				limits["requestsPerMinute"] = 100000
				prompt = strings.Repeat("one ", 256) + "Say hello."
			}
			var inputPrice, outputPrice, budget *big.Rat
			if mode == "budget" {
				inputPrice, outputPrice = tokenPrices(t, "e2e-qwen")
				maxPrice := new(big.Rat).Set(inputPrice)
				if outputPrice.Cmp(maxPrice) > 0 {
					maxPrice.Set(outputPrice)
				}
				budget = new(big.Rat).Mul(maxPrice, big.NewRat(64, 1000000))
				limits["requestsPerMinute"] = 100000
				limits["tokensPerMinute"] = 1000000
				limits["budget"] = map[string]any{"period": "total", "amount": budget.FloatString(9)}
			}
			key, id, _ := issueKey(t, "tenant-aicust1", nil, limits)
			config := map[string]any{"url": publicBase + "/v1/chat/completions", "requests": 200, "concurrency": 200, "simultaneous": true, "alignMinute": true, "body": map[string]any{"model": "e2e-qwen", "messages": []any{map[string]any{"role": "user", "content": prompt}}, "max_tokens": 16, "stream": true, "stream_options": map[string]any{"include_usage": true}}}
			out := configuredLoad(t, r, key, config)
			if len(out.Requests) != 200 {
				t.Fatal("A6 requires all 200 results")
			}
			accepted, rejected, tokens, maxTokens := 0, 0, 0, 0
			for _, v := range out.Requests {
				switch v.Status {
				case 200:
					accepted++
					tokens += v.Tokens
					if v.Tokens > maxTokens {
						maxTokens = v.Tokens
					}
					if !v.Complete {
						t.Error("accepted stream truncated")
					}
				case 429:
					if mode == "budget" {
						t.Error("budget test hit rate limit")
					}
					rejected++
					if !v.RetryAfter {
						t.Error("429 missing Retry-After")
					}
				case 402:
					if mode != "budget" {
						t.Error("rate test hit balance limit")
					}
					rejected++
				default:
					t.Errorf("unexpected load status %d", v.Status)
				}
			}
			r.Measured[mode] = map[string]any{"accepted": accepted, "rejected": rejected, "tokens": tokens, "maxRequestTokens": maxTokens}
			if accepted == 0 || rejected == 0 {
				t.Error("test did not exercise both admission and rejection")
			}
			if mode == "rpm" && accepted > 63 {
				t.Errorf("accepted %d >60+3", accepted)
			}
			if mode == "tpm" && tokens > 10000+3*maxTokens {
				t.Errorf("tokens %d exceed 10000+3*%d", tokens, maxTokens)
			}
			if mode == "budget" {
				db := usageDB(t)
				var count int
				poll(t, "accepted budget events flushed", time.Minute, func() bool {
					return db.QueryRow(context.Background(), "SELECT count(*) FROM usage_events WHERE tenant=$1 AND key_id=$2 AND status_code<400", "tenant-aicust1", id).Scan(&count) == nil && count == accepted
				})
				rows, err := db.Query(context.Background(), "SELECT input_tokens, output_tokens FROM usage_events WHERE tenant=$1 AND key_id=$2 AND status_code<400", "tenant-aicust1", id)
				if err != nil {
					t.Fatal("usage pricing query failed")
				}
				defer rows.Close()
				total, worst := new(big.Rat), new(big.Rat)
				for rows.Next() {
					var in, out int64
					if rows.Scan(&in, &out) != nil {
						t.Fatal("invalid usage row")
					}
					cost := new(big.Rat).Add(new(big.Rat).Mul(inputPrice, big.NewRat(in, 1000000)), new(big.Rat).Mul(outputPrice, big.NewRat(out, 1000000)))
					total.Add(total, cost)
					if cost.Cmp(worst) > 0 {
						worst.Set(cost)
					}
				}
				if rows.Err() != nil {
					t.Fatal("incomplete usage query")
				}
				bound := new(big.Rat).Add(budget, new(big.Rat).Mul(worst, big.NewRat(3, 1)))
				r.Measured["budgetSpent"] = total.FloatString(9)
				r.Measured["budgetOvershootBound"] = bound.FloatString(9)
				r.Measured["unflushedAcceptedEvents"] = 0
				if total.Cmp(bound) > 0 {
					t.Error("budget overspend exceeds one request per replica")
				}
			}
		})
	}
}

func tokenPrices(t *testing.T, model string) (*big.Rat, *big.Rat) {
	t.Helper()
	api := resourceClient(t, managementConfig(t), "tenant-aiprov", "ratecards")
	cards, err := api.List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal("rate cards unavailable")
	}
	var selected *unstructured.Unstructured
	var at time.Time
	for i := range cards.Items {
		card := &cards.Items[i]
		timestamp, _, _ := unstructured.NestedString(card.Object, "spec", "effectiveFrom")
		when, err := time.Parse(time.RFC3339, timestamp)
		if err != nil || when.After(time.Now()) {
			continue
		}
		_, exists, _ := unstructured.NestedMap(card.Object, "spec", "tokens", model)
		if exists && (selected == nil || when.After(at)) {
			selected = card
			at = when
		}
	}
	if selected == nil {
		t.Fatal("no effective token RateCard for fixture model")
	}
	parse := func(field string) *big.Rat {
		value, _, _ := unstructured.NestedString(selected.Object, "spec", "tokens", model, field)
		n, ok := new(big.Rat).SetString(value)
		if !ok || n.Sign() <= 0 {
			t.Fatal("positive token price required to exercise budget")
		}
		return n
	}
	return parse("inputPerMillion"), parse("outputPerMillion")
}
func init() { drivers["A6"] = distributedLimits }
