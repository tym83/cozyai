package rag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGrounding(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		allow          bool
	}{
		{"supported", `{"supported_percent":95,"citations":["c"]}`, true},
		{"below threshold", `{"supported_percent":89,"citations":["c"]}`, false},
		{"invented source", `{"supported_percent":100,"citations":["other"]}`, false},
		{"no evidence", `{"supported_percent":100,"citations":[]}`, false},
		{"malformed", "I think so", false},
		{"trailing object", `{"supported_percent":100,"citations":["c"]} {}`, false},
		{"duplicate citations", `{"supported_percent":95,"citations":["c","c"]}`, false},
		{"out of range", `{"supported_percent":101,"citations":["c"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": tc.response}}}})
			}))
			defer s.Close()
			g := Gateway{Client: JSONClient{BaseURL: s.URL, Token: "user", Transport: s.Client().Transport}, GroundingModel: "approved-judge"}
			err := g.Grounding(t.Context(), "claim", []Chunk{{ID: "c", Text: "evidence"}}, 90)
			if (err == nil) != tc.allow {
				t.Fatal(err)
			}
		})
	}
}

func TestGroundingRejectsIncompleteOrRefusedJudgment(t *testing.T) {
	for _, envelope := range []string{
		`{"choices":[{"finish_reason":"length","message":{"content":"{\"supported_percent\":100,\"citations\":[\"c\"]}"}}]}`,
		`{"choices":[{"finish_reason":"stop","message":{"refusal":"refused","content":"{\"supported_percent\":100,\"citations\":[\"c\"]}"}}]}`,
		`{"choices":[{"finish_reason":"stop","message":{"tool_calls":[{}],"content":"{\"supported_percent\":100,\"citations\":[\"c\"]}"}}]}`,
	} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(envelope)) }))
		g := Gateway{Client: JSONClient{BaseURL: server.URL, Token: "user", Transport: server.Client().Transport}, GroundingModel: "judge"}
		if err := g.Grounding(t.Context(), "claim", []Chunk{{ID: "c", Text: "source"}}, 90); err == nil {
			t.Error("unsafe judgment accepted")
		}
		server.Close()
	}
}
