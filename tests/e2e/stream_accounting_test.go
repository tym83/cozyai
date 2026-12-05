//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func streamDrain(t *testing.T, r *result) {
	api, name := inferenceFixture(t, "a4", func(spec map[string]any) {
		spec["scaling"].(map[string]any)["minReplicas"] = int64(1)
	})
	// Drain acceptance needs a running stream; cold activation has its own A3.
	endpointState(t, api, name, "Ready", 10*time.Minute)
	key, _, _ := issueKey(t, "tenant-aicust1", nil, nil)
	client := sdkClient(key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	stream := client.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{Model: name, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Count from one to one hundred, spelling out every number. Continue until one hundred.")}, MaxTokens: openai.Int(256)})
	defer stream.Close()
	chunks := 0
	finished := false
	var started time.Time
	patched := false
	for stream.Next() {
		chunk := stream.Current()
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				chunks++
			}
			if choice.FinishReason != "" {
				finished = true
			}
		}
		if chunks > 0 && !patched {
			started = time.Now()
			_, err := api.Patch(ctx, name, types.MergePatchType, []byte(`{"spec":{"scaling":{"minReplicas":0,"maxReplicas":1,"idleTimeout":"1s","targetInFlight":1}}}`), metav1.PatchOptions{})
			if err != nil {
				t.Fatal(err)
			}
			patched = true
		}
	}
	r.Measured["streamChunks"] = chunks
	if !started.IsZero() {
		r.Measured["streamSeconds"] = time.Since(started).Seconds()
	}
	r.Measured["finished"] = finished
	if stream.Err() != nil || !finished || chunks < 2 || !patched {
		t.Fatal("stream did not survive drain/scale-to-zero settings")
	}
	if time.Since(started) < 2*time.Second {
		t.Fatal("stream did not span idle threshold; cannot claim drain coverage")
	}
	endpointState(t, api, name, "Idle", time.Minute)
}

func tokenAccounting(t *testing.T, r *result) {
	db := usageDB(t)
	key, id, _ := issueKey(t, "tenant-aicust1", nil, map[string]any{"tokensPerMinute": 1000000})
	client := sdkClient(key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var response *http.Response
	completed, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: "e2e-qwen", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Say hello.")}, MaxTokens: openai.Int(32)}, option.WithResponseInto(&response))
	if err != nil {
		t.Fatal("model request failed")
	}
	var input, output int64
	poll(t, "completed token event", time.Minute, func() bool {
		return db.QueryRow(ctx, "SELECT input_tokens,output_tokens FROM usage_events WHERE tenant=$1 AND key_id=$2 AND status_code<400 ORDER BY started_at LIMIT 1", "tenant-aicust1", id).Scan(&input, &output) == nil
	})
	r.Measured["modelInputTokens"] = completed.Usage.PromptTokens
	r.Measured["modelOutputTokens"] = completed.Usage.CompletionTokens
	r.Measured["ledgerInputTokens"] = input
	r.Measured["ledgerOutputTokens"] = output
	if input != completed.Usage.PromptTokens || output != completed.Usage.CompletionTokens {
		t.Error("ledger tokens differ from model usage")
	}
	stream := client.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{Model: "e2e-qwen", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Count from one to one hundred.")}, MaxTokens: openai.Int(256)})
	if !stream.Next() {
		_ = stream.Close()
		t.Fatal("cannot start abort fixture stream")
	}
	_ = stream.Close()
	var estimated int
	poll(t, "estimated abort event", time.Minute, func() bool {
		return db.QueryRow(ctx, "SELECT count(*) FROM usage_events WHERE tenant=$1 AND key_id=$2 AND estimated=true", "tenant-aicust1", id).Scan(&estimated) == nil && estimated > 0
	})
	r.Measured["estimatedAbortEvents"] = estimated
	badKey, badID, _ := issueKey(t, "tenant-aicust1", nil, map[string]any{"tokensPerMinute": 1000000})
	code, _, err := tenantRequest(ctx, "tenant-aicust1", badKey, "POST", "/v1/chat/completions", map[string]any{"model": "e2e-qwen", "messages": []any{map[string]any{"role": "user", "content": strings.Repeat("one ", 1024)}}, "max_tokens": 16})
	r.Measured["backendErrorStatus"] = code
	if err != nil || code < 400 || code == 401 || code == 403 || code == 429 {
		t.Fatal("over-context request did not reach a model error")
	}
	var observed int
	poll(t, "backend error usage observation", time.Minute, func() bool {
		return db.QueryRow(ctx, "SELECT count(*) FROM usage_events WHERE tenant=$1 AND key_id=$2 AND status_code>=400", "tenant-aicust1", badID).Scan(&observed) == nil && observed > 0
	})
	// Give the documented ten-second evaluator two complete cycles before checking.
	timer := time.NewTimer(21 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		t.Fatal("accounting deadline")
	case <-timer.C:
	}
	var charges int
	if err = db.QueryRow(ctx, "SELECT count(*) FROM balance_updates b JOIN usage_events u ON b.idempotency_key='charge/tokens/'||u.request_id WHERE u.tenant=$1 AND u.key_id=$2", "tenant-aicust1", badID).Scan(&charges); err != nil {
		t.Fatal("cannot inspect error charges")
	}
	r.Measured["backendErrorCharges"] = charges
	if charges != 0 {
		t.Error("model errors were billed")
	}
}
func init() { drivers["A4"] = streamDrain; drivers["A7"] = tokenAccounting }
