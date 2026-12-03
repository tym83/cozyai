package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// inspectSSE buffers a complete sensitive response before releasing any bytes.
// Fields are joined across deltas (including tool arguments), so splitting an
// identifier across arbitrarily small events does not bypass inspection.
// The caller bounds wall time by closing the upstream body on its deadline.
func inspectSSE(r io.Reader, filter func([]byte) ([]byte, error)) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 8<<20+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 8<<20 {
		return nil, io.ErrShortBuffer
	}
	var events []map[string]any
	var names []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var data []string
	name := ""
	done := false
	flush := func() error {
		if len(data) == 0 {
			name = ""
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		if payload == "[DONE]" {
			done = true
			name = ""
			return nil
		}
		if done {
			return errors.New("event after stream terminator")
		}
		var event map[string]any
		decoder := json.NewDecoder(strings.NewReader(payload))
		decoder.UseNumber()
		if decoder.Decode(&event) != nil || event == nil {
			return errors.New("invalid stream event")
		}
		events = append(events, event)
		names = append(names, name)
		name = ""
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return nil, err
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, errors.New("empty stream")
	}
	joined := map[string]string{}
	type field struct {
		set   func(any)
		group string
	}
	var fields []field
	var walk func(any, string)
	walk = func(v any, path string) {
		switch v := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				child := v[k]
				if path == "" && (k == "id" || k == "model" || k == "object") {
					continue
				}
				p := path + "/" + k
				if text, ok := child.(string); ok {
					joined[p] += text
					fields = append(fields, field{func(value any) { v[k] = value }, p})
				} else if number, ok := child.(json.Number); ok && k != "index" && k != "created" && k != "output_index" && k != "content_index" {
					joined[p] += number.String()
					fields = append(fields, field{func(value any) { v[k] = value }, p})
				} else {
					walk(child, p)
				}
			}
		case []any:
			for i, child := range v {
				index := i
				if m, ok := child.(map[string]any); ok {
					if number, ok := m["index"].(json.Number); ok {
						if n, err := number.Int64(); err == nil && n >= 0 && n <= 1024 {
							index = int(n)
						}
					}
				}
				p := fmt.Sprintf("%s/%d", path, index)
				switch value := child.(type) {
				case string:
					joined[p] += value
					fields = append(fields, field{func(value any) { v[i] = value }, p})
				case json.Number:
					joined[p] += value.String()
					fields = append(fields, field{func(value any) { v[i] = value }, p})
				default:
					walk(child, p)
				}
			}
		}
	}
	for _, event := range events {
		path := ""
		if index, ok := event["output_index"].(json.Number); ok {
			path = "/output/" + index.String()
		}
		if index, ok := event["content_index"].(json.Number); ok {
			path += "/content/" + index.String()
		}
		walk(event, path)
	}
	b, _ := json.Marshal(joined)
	checked, err := filter(b)
	if err != nil {
		return nil, err
	}
	var masked map[string]string
	if json.Unmarshal(checked, &masked) != nil || len(masked) != len(joined) {
		return nil, errors.New("invalid stream inspection")
	}
	for key := range joined {
		if _, ok := masked[key]; !ok {
			return nil, errors.New("missing stream field")
		}
	}
	seen := map[string]bool{}
	for _, f := range fields {
		if joined[f.group] == masked[f.group] {
			continue
		}
		if !seen[f.group] {
			f.set(masked[f.group])
			seen[f.group] = true
		} else {
			f.set("")
		}
	}
	var out bytes.Buffer
	for i, event := range events {
		if names[i] != "" {
			fmt.Fprintf(&out, "event: %s\n", names[i])
		}
		b, _ := json.Marshal(event)
		fmt.Fprintf(&out, "data: %s\n\n", b)
	}
	if done {
		out.WriteString("data: [DONE]\n\n")
	}
	return out.Bytes(), nil
}
