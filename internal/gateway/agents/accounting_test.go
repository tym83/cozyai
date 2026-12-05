package agents

import (
	"encoding/json"
	"testing"
)

func TestReadExternalUsage(t *testing.T) {
	for _, body := range []string{`{}`, `{"usage":{}}`, `{"usage":{"prompt_tokens":1}}`, `{"usage":{"prompt_tokens":1.5,"completion_tokens":0}}`, `{"usage":{"prompt_tokens":-1,"completion_tokens":0}}`, `{"usage":{"prompt_tokens":1,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":1,"cache_write_tokens":1}}}`, `{"usage":{"prompt_tokens":9223372036854775808,"completion_tokens":0}}`} {
		if _, err := ReadUsage(json.RawMessage(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	c, err := ReadUsage(json.RawMessage(`{"usage":{"prompt_tokens":0,"completion_tokens":0}}`))
	if err != nil || c.Input != 0 || c.Output != 0 {
		t.Fatalf("explicit zero %+v %v", c, err)
	}
}
