package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

type answerRecorderFunc func(context.Context, rag.Principal, rag.GeneratedAnswer) (string, error)

func (f answerRecorderFunc) RecordAnswer(ctx context.Context, p rag.Principal, a rag.GeneratedAnswer) (string, error) {
	return f(ctx, p, a)
}

func TestGroundedAnswerPipeline(t *testing.T) {
	for _, scenario := range []string{"success", "success-default", "success-saved", "success-saved-hidden", "save-failed", "save-missing-system", "save-revoked", "save-config-changed", "empty", "revoked-before-generation", "revoked-during-generation", "uncited-revoked", "changed-content", "revoked-during-judge", "invented-citation", "judge-rejects", "judge-unavailable", "configuration-changed", "audit-release-failed", "audit-evidence-failed"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now()
			generated, judged, checks := 0, 0, 0
			var logs bytes.Buffer
			k := Knowledge{AISystem: "research", Name: "kb", EmbeddingModel: "embed", Dimensions: 2, AnswerModel: "answer-model", GroundingModel: "judge", GroundingThresholdPercent: 90}
			var saveRevoked atomic.Bool
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if r.URL.Path == "/embeddings" || r.URL.Path == "/chat/completions" {
					if r.Header.Get("Authorization") != "Bearer alice" || r.Header.Get("X-Tenant") != "tenant-bank" {
						t.Error("user identity lost")
					}
				}
				switch r.URL.Path {
				case "/embeddings":
					_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2]}]}`))
				case "/chat/completions":
					var content string
					switch body["model"] {
					case "answer-model":
						generated++
						content = `{"answer":"private-answer","citations":["c1"]}`
						if scenario == "invented-citation" {
							content = `{"answer":"private-answer","citations":["fabricated"]}`
						}
					case "judge":
						judged++
						if scenario == "judge-unavailable" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						content = `{"supported_percent":95,"citations":["c1"]}`
						if scenario == "judge-rejects" {
							content = `{"supported_percent":89,"citations":["c1"]}`
						}
						if scenario == "configuration-changed" {
							k.Suspended = true
						}
					default:
						t.Error("client controlled model")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
				default:
					if r.Header.Get("api-key") != "read-only" {
						t.Error("index credential missing")
					}
					must := body["filter"].(map[string]any)["must"].([]any)
					if len(must) < 4 {
						t.Fatal("mandatory ACL filter absent")
					}
					scroll := strings.Contains(r.URL.Path, "scroll")
					if scroll {
						checks++
						if r.URL.Query().Get("consistency") != "all" || len(must) != 5 {
							t.Error("snapshot check does not bind IDs/replicas")
						}
					}
					points := []any{}
					for _, id := range []string{"c1", "c2"} {
						revoked := saveRevoked.Load() || scenario == "empty" || (scenario == "revoked-before-generation" && scroll) || (scenario == "revoked-during-generation" && generated > 0) || (scenario == "uncited-revoked" && generated > 0 && id == "c2") || (scenario == "revoked-during-judge" && judged > 0)
						if revoked {
							continue
						}
						text := "private-source-" + id
						if scenario == "changed-content" && generated > 0 {
							text = "changed source"
						}
						points = append(points, map[string]any{"id": id, "payload": map[string]any{"tenant": "tenant-bank", "knowledge_base": "kb", "document": "doc-" + id, "groups": []string{"risk"}, "acl_checked_at": now.UnixMilli(), "text": text}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
				}
			}))
			defer upstream.Close()
			server := Server{Audit: testAudit(t), Tenant: "tenant-bank", Auth: authenticator(func(context.Context, string) (rag.Principal, error) {
				return rag.Principal{Tenant: "tenant-bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}, nil
			}), Knowledge: func() (Knowledge, error) { return k, nil }, Gateway: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}, Index: rag.Qdrant{Collection: "kb", Client: rag.JSONClient{BaseURL: upstream.URL, APIKey: "read-only", Transport: upstream.Client().Transport}}, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			if scenario == "audit-release-failed" || scenario == "audit-evidence-failed" {
				sink := server.Audit
				server.Audit = auditFunc(func(e audit.Event) error {
					if scenario == "audit-release-failed" && strings.HasSuffix(e.Action, ".release") || scenario == "audit-evidence-failed" && strings.HasSuffix(e.Action, ".retrieved") {
						return errors.New("disk full")
					}
					return sink.Append(e)
				})
			}
			savedCalls := 0
			recorder := answerRecorderFunc(func(ctx context.Context, p rag.Principal, a rag.GeneratedAnswer) (string, error) {
				savedCalls++
				if ctx.Err() != nil || p.Subject != "alice" || p.Tenant != "tenant-bank" || a.AISystem != "research" || a.KnowledgeBase != "kb" || a.Question != "private-question" || a.Answer.Text != "private-answer" || len(a.References) != 2 || a.References[1].ID != "c2" {
					t.Fatal("trusted generation provenance lost")
				}
				if scenario == "save-failed" {
					return "", errors.New("sensitive storage error")
				}
				if scenario == "save-revoked" {
					saveRevoked.Store(true)
				}
				if scenario == "save-config-changed" {
					k.Suspended = true
				}
				return "01020304-1234-4567-89ab-010203040506", nil
			})
			if strings.Contains(scenario, "save") {
				server.Answers = recorder
				if scenario == "save-missing-system" {
					k.AISystem = ""
				}
			}
			body := `{"query":"private-question","include_references":true}`
			if scenario == "success-default" || scenario == "success-saved-hidden" {
				body = `{"query":"private-question"}`
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/answer", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer alice")
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, r)
			if strings.HasPrefix(scenario, "success") {
				wantChecks := 3
				if server.Answers != nil {
					wantChecks++
				}
				if w.Code != 200 || !strings.Contains(w.Body.String(), "private-answer") || checks != wantChecks || generated != 1 || judged != 1 {
					t.Fatalf("status %d checks %d generation %d judge %d: %s", w.Code, checks, generated, judged, w.Body.String())
				}
			} else if w.Code == 200 || strings.Contains(w.Body.String(), "private-") {
				t.Fatalf("unverified answer exposed: %d %s", w.Code, w.Body.String())
			}
			if strings.HasPrefix(scenario, "success-saved") && (savedCalls != 1 || !strings.Contains(w.Body.String(), "saved_answer_id")) {
				t.Fatal("missing saved receipt")
			}
			if scenario == "success-saved-hidden" && strings.Contains(w.Body.String(), "references") {
				t.Fatal("optional references exposed")
			}
			if scenario == "save-missing-system" && savedCalls != 0 {
				t.Fatal("unbound system reached persistence")
			}
			if scenario == "success" {
				assertAnswerProvenance(t, w.Body.Bytes())
			}
			if scenario == "success-default" {
				assertDefaultAnswer(t, w.Body.Bytes())
			}
			if scenario == "judge-unavailable" && (w.Code != 502 || !strings.Contains(w.Body.String(), "grounding_unavailable")) {
				t.Fatal("outage was reported as a grounding decision", w.Code, w.Body.String())
			}
			if scenario == "judge-rejects" && (w.Code != 422 || !strings.Contains(w.Body.String(), "answer_not_grounded")) {
				t.Fatal("grounding rejection classification lost", w.Code, w.Body.String())
			}
			if (scenario == "empty" || scenario == "revoked-before-generation" || scenario == "audit-evidence-failed") && generated != 0 {
				t.Fatal("generation saw forbidden/no evidence")
			}
			if scenario == "uncited-revoked" && judged != 0 {
				t.Fatal("uncited revoked evidence reached judge")
			}
			if strings.Contains(logs.String(), "private-") {
				t.Fatal("content persisted in audit")
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("cache protection absent")
			}
		})
	}
}

func assertDefaultAnswer(t *testing.T, body []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) != 2 || fields["answer"] == nil || fields["citations"] == nil {
		t.Fatal("default answer contract changed")
	}
}

func assertAnswerProvenance(t *testing.T, body []byte) {
	t.Helper()
	var envelope struct {
		References    []rag.Reference `json:"references"`
		KnowledgeBase string          `json:"knowledge_base"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.KnowledgeBase != "kb" || len(envelope.References) != 2 {
		t.Fatal("missing complete server provenance")
	}
	for i, id := range []string{"c1", "c2"} {
		digest := sha256.Sum256([]byte("private-source-" + id))
		if envelope.References[i] != (rag.Reference{ID: id, Document: "doc-" + id, SHA256: hex.EncodeToString(digest[:])}) {
			t.Fatal("provenance lost uncited inputs or exact content binding")
		}
	}
}
