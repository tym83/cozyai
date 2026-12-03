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
		{"out of range", `{"supported_percent":101,"citations":["c"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": tc.response}}}})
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
