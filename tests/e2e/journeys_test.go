//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
)

func serverlessJourney(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 2)
	poll(t, "initial zero workers", 2*time.Minute, func() bool { return len(f.pods(t)) == 0 })
	url, observe := webhookReceiver(t, f.tenant)
	var result loadResult
	raw := pythonJob(t, r, loadScript, map[string]any{"url": publicBase + "/v2/" + f.id + "/run", "requests": 100, "concurrency": 10, "body": map[string]any{"input": map[string]any{"echo": "journey", "sleep": 2}, "webhook": url}}, f.key, 10*time.Minute)
	if json.Unmarshal(raw, &result) != nil || len(result.Requests) != 100 {
		t.Fatal("invalid journey submission results")
	}
	ids := map[string]bool{}
	for _, request := range result.Requests {
		if request.Status != 200 || request.JobID == "" || ids[request.JobID] {
			t.Fatal("job submission failed or duplicate identity")
		}
		ids[request.JobID] = true
	}
	maxPods := 0
	poll(t, "100 serverless jobs complete", 10*time.Minute, func() bool {
		n := len(f.pods(t))
		if n > maxPods {
			maxPods = n
		}
		complete := 0
		for id := range ids {
			v := f.call(t, "GET", "/status/"+id, nil)
			if v["status"] == "COMPLETED" {
				complete++
			}
			if v["status"] == "FAILED" {
				t.Fatal("journey handler failed")
			}
		}
		r.Measured["completed"] = complete
		return complete == 100
	})
	if maxPods == 0 || maxPods > 2 {
		t.Error("unexpected worker scale maximum", maxPods)
	}
	poll(t, "100 signed webhooks delivered", 5*time.Minute, func() bool {
		observations := observe()
		count := 0
		for id := range ids {
			v := observations[id]
			if v.Attempts >= 2 && v.ValidSignature {
				count++
			}
		}
		r.Measured["signedWebhooks"] = count
		return count == 100
	})
	poll(t, "final zero workers", 3*time.Minute, func() bool { return len(f.pods(t)) == 0 })
	db := usageDB(t)
	var intervals int
	poll(t, "closed billed worker intervals", 2*time.Minute, func() bool {
		return db.QueryRow(context.Background(), `SELECT count(*) FROM usage_intervals WHERE tenant=$1 AND namespace=$2 AND product='serverless-worker' AND end_at IS NOT NULL AND charged_until=end_at`, f.tenant, f.namespace).Scan(&intervals) == nil && intervals > 0
	})
	r.Measured["scale"] = []int{0, maxPods, 0}
	r.Measured["closedWorkerIntervals"] = intervals
}

func tokenJourney(t *testing.T, r *result) {
	key, id, _ := issueKey(t, "tenant-aicust1", []string{"e2e-qwen"}, map[string]any{"requestsPerMinute": 60, "tokensPerMinute": 10000})
	client := sdkClient(key)
	ctx, c := context.WithTimeout(context.Background(), 10*time.Minute)
	defer c()
	v, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: "e2e-qwen", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Say hello")}, MaxTokens: openai.Int(16)})
	if err != nil || v.Usage.TotalTokens == 0 {
		t.Fatal("SDK inference failed")
	}
	stream := client.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{Model: "e2e-qwen", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Count from one to twenty")}, MaxTokens: openai.Int(64)})
	chunks := 0
	for stream.Next() {
		chunks++
	}
	_ = stream.Close()
	if stream.Err() != nil || chunks < 2 {
		t.Fatal("journey streaming failed")
	}
	r.Measured["streamChunks"] = chunks
	input := "{\"custom_id\":\"journey-1\",\"method\":\"POST\",\"url\":\"/v1/chat/completions\",\"body\":{\"model\":\"e2e-qwen\",\"messages\":[{\"role\":\"user\",\"content\":\"Say hello\"}],\"max_tokens\":16}}\n"
	file, err := client.Files.New(ctx, openai.FileNewParams{File: strings.NewReader(input), Purpose: openai.FilePurposeBatch})
	if err != nil {
		t.Fatal("batch file upload failed")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		if _, err := client.Files.Delete(ctx, file.ID); err != nil {
			t.Error("batch input cleanup failed")
		}
	})
	batch, err := client.Batches.New(ctx, openai.BatchNewParams{InputFileID: file.ID, Endpoint: openai.BatchNewParamsEndpointV1ChatCompletions, CompletionWindow: openai.BatchNewParamsCompletionWindow24h})
	if err != nil {
		t.Fatal("batch submission failed")
	}
	poll(t, "batch completion", 5*time.Minute, func() bool {
		batch, err = client.Batches.Get(ctx, batch.ID)
		if err != nil {
			t.Fatal("batch status failed")
		}
		if batch.Status == "failed" || batch.Status == "expired" {
			t.Fatal("batch failed")
		}
		return batch.Status == "completed"
	})
	if batch.RequestCounts.Completed != 1 || batch.RequestCounts.Failed != 0 || batch.OutputFileID == "" {
		t.Fatal("batch counts mismatch")
	}
	response, err := client.Files.Content(ctx, batch.OutputFileID)
	if err != nil {
		t.Fatal("batch output unavailable")
	}
	output, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if err != nil || !strings.Contains(string(output), "journey-1") {
		t.Fatal("batch output identity mismatch")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		_, _ = client.Files.Delete(ctx, batch.OutputFileID)
	})
	out := configuredLoad(t, r, key, map[string]any{"url": publicBase + "/v1/chat/completions", "requests": 100, "concurrency": 20, "body": map[string]any{"model": "e2e-qwen", "messages": []any{map[string]any{"role": "user", "content": "Hello"}}, "max_tokens": 1}})
	rejected := 0
	for _, request := range out.Requests {
		if request.Status == 429 {
			rejected++
		} else if request.Status != 200 {
			t.Error("unexpected limit probe status", request.Status)
		}
	}
	if rejected == 0 {
		t.Error("journey limit was not enforced")
	}
	r.Measured["limitRejections"] = rejected
	db := usageDB(t)
	var events, attributed int
	poll(t, "model-attributed usage", 2*time.Minute, func() bool {
		return db.QueryRow(context.Background(), `SELECT count(*),count(*) FILTER (WHERE model='e2e-qwen') FROM usage_events WHERE key_id=$1`, id).Scan(&events, &attributed) == nil && events >= 3
	})
	r.Measured["usageEvents"] = events
	if attributed != events {
		t.Error("usage attributed to wrong model")
	}
}
func init() { drivers["J2"] = serverlessJourney; drivers["J3"] = tokenJourney }
