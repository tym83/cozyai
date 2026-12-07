package rag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGenerationRejectsUntrustedOutput(t *testing.T) {
	for _, tc := range []struct{ name, content, finish string }{
		{"truncated", `{"answer":"claim","citations":["c"]}`, "length"},
		{"unknown citation", `{"answer":"claim","citations":["other"]}`, "stop"},
		{"duplicate citation", `{"answer":"claim","citations":["c","c"]}`, "stop"},
		{"extra field", `{"answer":"claim","citations":["c"],"url":"https://evil.invalid"}`, "stop"},
		{"trailing JSON", `{"answer":"claim","citations":["c"]}{}`, "stop"},
		{"no answer", `{"answer":"","citations":[]}`, "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": tc.finish, "message": map[string]string{"content": tc.content}}}})
			}))
			defer s.Close()
			g := Gateway{Client: JSONClient{BaseURL: s.URL, Token: "user", Transport: s.Client().Transport}}
			if _, err := g.Generate(t.Context(), "answer", "question", []Chunk{{ID: "c", Text: "evidence"}}, 1024); err == nil {
				t.Fatal("untrusted output accepted")
			}
		})
	}
	g := Gateway{Client: JSONClient{BaseURL: "https://never.invalid", Token: "user"}}
	if _, err := g.Generate(t.Context(), "answer", "question", []Chunk{{ID: "c", Text: strings.Repeat("a", MaxEvidenceBytes+1)}}, 1024); err == nil {
		t.Fatal("unbounded evidence accepted")
	}
}
