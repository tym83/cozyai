package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type counts struct {
	Input, Output, Cached int64
	Exact                 bool
	DeltaBytes            int64
}

func (c *counts) observe(b []byte) {
	var v map[string]json.RawMessage
	if json.Unmarshal(b, &v) != nil {
		return
	}
	if r := v["response"]; len(r) > 0 {
		c.observe(r)
	}
	if u := v["usage"]; len(u) > 0 && string(u) != "null" {
		var a struct {
			Prompt        int64 `json:"prompt_tokens"`
			Input         int64 `json:"input_tokens"`
			Completion    int64 `json:"completion_tokens"`
			Output        int64 `json:"output_tokens"`
			PromptDetails struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			InputDetails struct {
				Cached int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		}
		if json.Unmarshal(u, &a) == nil {
			c.Input = max(a.Prompt, a.Input)
			c.Output = max(a.Completion, a.Output)
			c.Cached = min(c.Input, max(a.PromptDetails.Cached, a.InputDetails.Cached))
			c.Exact = true
		}
	}
	var choices []struct {
		Text    string          `json:"text"`
		Delta   json.RawMessage `json:"delta"`
		Message json.RawMessage `json:"message"`
	}
	_ = json.Unmarshal(v["choices"], &choices)
	for _, ch := range choices {
		c.DeltaBytes += int64(len(ch.Text))
		if len(ch.Delta) > 0 {
			c.DeltaBytes += textBytes(ch.Delta)
		} else {
			c.DeltaBytes += textBytes(ch.Message)
		}
	}
	var delta string
	if json.Unmarshal(v["delta"], &delta) == nil {
		c.DeltaBytes += int64(len(delta))
	}
}
func textBytes(b []byte) int64 {
	var x any
	if json.Unmarshal(b, &x) != nil {
		return 0
	}
	var count func(any) int64
	count = func(v any) int64 {
		switch v := v.(type) {
		case string:
			return int64(len(v))
		case map[string]any:
			var n int64
			for k, x := range v {
				if k == "role" || k == "type" || k == "id" {
					continue
				}
				n += count(x)
			}
			return n
		case []any:
			var n int64
			for _, x := range v {
				n += count(x)
			}
			return n
		}
		return 0
	}
	return count(x)
}

// streamSSE reads one bounded event at a time. A blocked downstream write stops
// upstream reads, preserving backpressure rather than buffering the stream.
func streamSSE(w http.ResponseWriter, r io.Reader, c *counts, include bool, filter func([]byte) ([]byte, error), first func()) error {
	br := bufio.NewReaderSize(r, 32<<10)
	var event bytes.Buffer
	sent := false
	flush := func() error {
		b := append([]byte(nil), event.Bytes()...)
		event.Reset()
		lines := bytes.Split(b, []byte("\n"))
		var data [][]byte
		for _, line := range lines {
			if bytes.HasPrefix(line, []byte("data:")) {
				data = append(data, bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))))
			}
		}
		payload := bytes.Join(data, []byte("\n"))
		if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
			c.observe(payload)
			if !include {
				var obj map[string]json.RawMessage
				if json.Unmarshal(payload, &obj) == nil {
					if _, ok := obj["usage"]; ok {
						delete(obj, "usage")
						if choices, ok := obj["choices"]; ok && string(bytes.TrimSpace(choices)) == "[]" {
							return nil
						}
						payload, _ = json.Marshal(obj)
						b = replaceData(lines, payload)
					}
				}
			}
			if filter != nil {
				masked, err := filter(payload)
				if err != nil {
					return err
				}
				if !bytes.Equal(masked, payload) {
					b = replaceData(lines, masked)
				}
			}
		}
		if !sent && len(payload) > 0 {
			sent = true
			if first != nil {
				first()
			}
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	for {
		line, err := br.ReadString('\n')
		if event.Len()+len(line) > 4<<20 {
			return io.ErrShortBuffer
		}
		event.WriteString(line)
		if strings.TrimSpace(line) == "" && event.Len() > 0 {
			if e := flush(); e != nil {
				return e
			}
		}
		if err != nil {
			if err == io.EOF && event.Len() > 0 {
				return flush()
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
func replaceData(lines [][]byte, payload []byte) []byte {
	var b bytes.Buffer
	written := false
	for _, l := range lines {
		if bytes.HasPrefix(l, []byte("data:")) {
			if !written {
				b.WriteString("data: ")
				b.Write(payload)
				b.WriteByte('\n')
				written = true
			}
			continue
		}
		b.Write(l)
		b.WriteByte('\n')
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}
