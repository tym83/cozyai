//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

const publicBase = "https://ai.workshop.aenix.io"

func tenantRequest(ctx context.Context, tenant, token, method, path string, body any) (int, []byte, error) {
	var b []byte
	var err error
	if body != nil {
		b, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, publicBase+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Tenant", tenant)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("public HTTP transport failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if len(raw) > 4<<20 {
		return resp.StatusCode, nil, fmt.Errorf("public response exceeds limit")
	}
	return resp.StatusCode, raw, err
}

func issueKey(t *testing.T, tenant string, allowed []string, limits map[string]any) (string, string, string) {
	t.Helper()
	identity := realIdentity(t, tenant, "tenant-admin")
	spec := map[string]any{"owner": map[string]any{"kind": "service", "name": "e2e"}, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "allowedModels": allowed}
	if limits != nil {
		if budget, ok := limits["budget"]; ok {
			spec["budget"] = budget
			delete(limits, "budget")
		}
		spec["limits"] = limits
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, raw, err := tenantRequest(ctx, tenant, identity.BearerToken, "POST", "/admin/v1/keys", map[string]any{"name": fmt.Sprintf("e2e-%d", time.Now().UnixNano()), "spec": spec})
	if err != nil || code != 201 {
		t.Fatalf("issue key: HTTP %d, error=%v (body redacted)", code, err)
	}
	var key struct{ ID, Key string }
	if json.Unmarshal(raw, &key) != nil || key.Key == "" || key.ID == "" {
		t.Fatal("invalid create-key response")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		code, _, err := tenantRequest(ctx, tenant, identity.BearerToken, "DELETE", "/admin/v1/keys/"+key.ID, nil)
		if err != nil || (code != 200 && code != 204 && code != 404) {
			t.Errorf("key cleanup HTTP %d: %v", code, err)
		}
	})
	return key.Key, key.ID, identity.BearerToken
}

func sdkClient(key string) openai.Client {
	return openai.NewClient(option.WithAPIKey(key), option.WithBaseURL(publicBase+"/v1"), option.WithMaxRetries(0), option.WithHTTPClient(&http.Client{Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}))
}

func openAICompatibility(t *testing.T, r *result) {
	key, _, _ := issueKey(t, "tenant-aicust1", nil, nil)
	client := sdkClient(key)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	model := "e2e-qwen"
	embedding := "e2e-embedding"
	t.Run("models", func(t *testing.T) {
		page, err := client.Models.List(ctx)
		if err != nil {
			t.Fatal("SDK models failed")
		}
		seen := map[string]bool{}
		for _, m := range page.Data {
			seen[m.ID] = true
		}
		if !seen[model] || !seen[embedding] {
			t.Fatal("provider fixture models are not visible")
		}
		r.Measured["models"] = len(page.Data)
	})
	t.Run("chat", func(t *testing.T) {
		v, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: model, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Say hello.")}, MaxTokens: openai.Int(32)})
		if err != nil {
			t.Fatal("SDK chat failed")
		}
		if len(v.Choices) == 0 || v.Usage.TotalTokens <= 0 {
			t.Fatal("chat missing choices or usage")
		}
		r.Measured["chatTokens"] = v.Usage.TotalTokens
	})
	t.Run("completions", func(t *testing.T) {
		v, err := client.Completions.New(ctx, openai.CompletionNewParams{Model: openai.CompletionNewParamsModel(model), Prompt: openai.CompletionNewParamsPromptUnion{OfString: openai.String("Hello")}, MaxTokens: openai.Int(16)})
		if err != nil || len(v.Choices) == 0 {
			t.Fatal("SDK completions failed")
		}
		r.Measured["completionChoices"] = len(v.Choices)
	})
	t.Run("responses", func(t *testing.T) {
		v, err := client.Responses.New(ctx, responses.ResponseNewParams{Model: model, Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Say hello.")}, MaxOutputTokens: openai.Int(32)})
		if err != nil || v.OutputText() == "" {
			t.Fatal("SDK responses failed")
		}
		r.Measured["responseCharacters"] = len(v.OutputText())
	})
	t.Run("embeddings", func(t *testing.T) {
		v, err := client.Embeddings.New(ctx, openai.EmbeddingNewParams{Model: embedding, Input: openai.EmbeddingNewParamsInputUnion{OfString: openai.String("query: hello")}})
		if err != nil || len(v.Data) != 1 || len(v.Data[0].Embedding) == 0 {
			t.Fatal("SDK embeddings failed")
		}
		r.Measured["embeddingDimensions"] = len(v.Data[0].Embedding)
	})
	t.Run("stream", func(t *testing.T) {
		stream := client.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{Model: model, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Count from one to twenty.")}, MaxTokens: openai.Int(64)})
		defer stream.Close()
		chunks := 0
		for stream.Next() {
			v := stream.Current()
			for _, choice := range v.Choices {
				if choice.Delta.Content != "" {
					chunks++
				}
			}
		}
		if stream.Err() != nil || chunks < 2 {
			t.Fatal("SDK stream was truncated or not incremental")
		}
		r.Measured["streamChunks"] = chunks
	})
	t.Run("tools-and-schema", func(t *testing.T) {
		for _, extra := range []map[string]any{
			{"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "weather", "parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}}}}}, "tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "weather"}}},
			{"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}, "additionalProperties": false}, "strict": true}}},
		} {
			body := map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "What is the weather in Paris?"}}, "max_tokens": 128}
			for k, v := range extra {
				body[k] = v
			}
			code, raw, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", "/v1/chat/completions", body)
			if err != nil || code != 200 {
				t.Fatalf("tool/schema request HTTP %d", code)
			}
			var v struct {
				Choices []struct {
					Message struct {
						Content   string
						ToolCalls []struct {
							Function struct{ Name, Arguments string }
						} `json:"tool_calls"`
					}
				}
			}
			if json.Unmarshal(raw, &v) != nil || len(v.Choices) != 1 {
				t.Fatal("invalid structured response")
			}
			if _, ok := extra["tools"]; ok {
				if len(v.Choices[0].Message.ToolCalls) != 1 || v.Choices[0].Message.ToolCalls[0].Function.Name != "weather" {
					t.Fatal("tool call not preserved")
				}
				r.Measured["toolCalls"] = 1
			} else {
				var content map[string]string
				if json.Unmarshal([]byte(v.Choices[0].Message.Content), &content) != nil || content["city"] == "" {
					t.Fatal("JSON schema not honored")
				}
				r.Measured["schemaValid"] = true
			}
		}
	})
}
func init() { drivers["A2"] = openAICompatibility }
