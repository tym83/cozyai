package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGuardedStreamEveryCardSplit(t *testing.T) {
	card := "4111111111111111"
	for split := 1; split < len(card); split++ {
		input := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\ndata: [DONE]\n\n", card[:split], card[split:])
		called := false
		out, err := inspectSSE(strings.NewReader(input), func(b []byte) ([]byte, error) {
			called = true
			var m map[string]string
			if err := json.Unmarshal(b, &m); err != nil {
				return nil, err
			}
			if m["/choices/0/delta/content"] != card {
				t.Fatalf("split %d: %s", split, b)
			}
			m["/choices/0/delta/content"] = "[REDACTED]"
			return json.Marshal(m)
		})
		if err != nil || !called || strings.Contains(string(out), card) || !strings.Contains(string(out), "REDACTED") {
			t.Fatalf("%s %v", out, err)
		}
	}
}
func TestGuardedStreamNoReleaseOnFailure(t *testing.T) {
	for _, input := range []string{"data: {\"text\":\"secret\"}\n\n", "data: invalid\n\n", strings.Repeat("x", (8<<20)+1)} {
		out, err := inspectSSE(strings.NewReader(input), func([]byte) ([]byte, error) { return nil, errors.New("blocked") })
		if err == nil || len(out) != 0 {
			t.Fatal("released uninspected bytes")
		}
	}
}
