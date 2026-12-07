package history

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/store/pgtest"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workbench/service"
)

func TestPostgresTrustedGenerationThroughHTTP(t *testing.T) {
	pool := pgtest.Pool(t)
	j, _, p, entry := fixture()
	// Source state predates the query, as required by the Qdrant prefilter.
	// Use a live verifier clock rather than fixture()'s frozen unit-test clock.
	j.Now = nil
	checkedAt := time.Now().Add(-time.Second).UnixMilli()
	j.Store = &contentlog.Store{Pool: pool, Crypto: &testCrypto{keys: map[string][]byte{}, destroyed: map[string]bool{}}}
	var revoked atomic.Bool
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/embeddings":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": []float64{1, 2}}}})
		case "/chat/completions":
			content := `{"supported_percent":100,"citations":["cited"]}`
			if request.Model == "answer" {
				b, _ := json.Marshal(rag.Answer{Text: entry.Answer, Citations: []string{"cited"}})
				content = string(b)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
		default:
			points := []any{}
			for _, ref := range entry.References {
				groups := p.Groups
				if revoked.Load() && ref.ID == "uncited" {
					groups = []string{"other"}
				}
				points = append(points, map[string]any{"id": ref.ID, "payload": map[string]any{"tenant": p.Tenant, "knowledge_base": entry.KnowledgeBase, "document": ref.Document, "text": "private source " + ref.ID, "groups": groups, "acl_checked_at": checkedAt}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
		}
	}))
	defer upstream.Close()
	auth := identityFunc(func(_ context.Context, token string) (rag.Principal, error) {
		if token != "user-token" {
			return rag.Principal{}, rag.ErrDenied
		}
		return p, nil
	})
	knowledge := service.Knowledge{AISystem: "research", Name: entry.KnowledgeBase, EmbeddingModel: "embed", Dimensions: 2, AnswerModel: "answer", GroundingModel: "judge"}
	server := service.Server{
		Tenant: p.Tenant, Auth: auth, Answers: j,
		Knowledge: func() (service.Knowledge, error) { return knowledge, nil },
		Audit:     auditFunc(func(audit.Event) error { return nil }),
		Gateway:   rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport},
		Index:     rag.Qdrant{Collection: "research", Client: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}},
	}
	// The shared recorder uses the in-process, per-call identity adapter; no
	// user's bearer is cached in the server's recorder.
	j.Sources = &server
	invoke := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/answer", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer user-token")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		return w
	}
	body, _ := json.Marshal(map[string]string{"query": entry.Question})
	response := invoke(string(body))
	var answer struct {
		rag.Answer
		SavedID    string          `json:"saved_answer_id"`
		References []rag.Reference `json:"references"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &answer) != nil || answer.SavedID == "" || answer.Text != entry.Answer || len(answer.References) != 0 {
		t.Fatal("trusted generation failed", response.Code, response.Body.String())
	}
	saved, err := j.Read(t.Context(), p, answer.SavedID, "approval")
	if err != nil || saved.Question != entry.Question || saved.Answer != entry.Answer || len(saved.References) != 2 || saved.References[1].ID != "uncited" || !reflect.DeepEqual(saved.Citations, []string{"cited"}) {
		t.Fatal("stored generation lost provenance", err)
	}
	for _, field := range []string{"owner", "references", "answer", "ai_system", "saved_answer_id"} {
		input, _ := json.Marshal(map[string]any{"query": entry.Question, field: "forged"})
		if w := invoke(string(input)); w.Code != http.StatusBadRequest {
			t.Fatal("browser provenance accepted", field, w.Code)
		}
	}
	var count int
	if err = pool.QueryRow(t.Context(), "SELECT count(*) FROM content_logs").Scan(&count); err != nil || count != 1 {
		t.Fatal("untrusted request reached storage", count, err)
	}
	revoked.Store(true)
	denied(t, j, p, answer.SavedID, ErrDenied)
}
