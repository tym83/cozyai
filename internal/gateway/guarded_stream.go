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
		return nil, fmt.Errorf("read buffered stream: %w", err)
	}
	if len(raw) > 8<<20 {
		return nil, io.ErrShortBuffer
	}
	events, names, done, err := parseSensitiveEvents(raw)
	if err != nil {
		return nil, err
	}
	fields := &streamFields{joined: map[string]string{}}
	for _, event := range events {
		path := ""
		if index, ok := event["output_index"].(json.Number); ok {
			path = "/output/" + index.String()
		}
		if index, ok := event["content_index"].(json.Number); ok {
			path += "/content/" + index.String()
		}
		fields.walk(event, path)
	}
	b, _ := json.Marshal(fields.joined)
	checked, err := filter(b)
	if err != nil {
		return nil, fmt.Errorf("inspect buffered stream: %w", err)
	}
	var masked map[string]string
	if json.Unmarshal(checked, &masked) != nil || len(masked) != len(fields.joined) {
		return nil, errors.New("invalid stream inspection")
	}
	for key := range fields.joined {
		if _, ok := masked[key]; !ok {
			return nil, errors.New("missing stream field")
		}
	}
	fields.apply(masked)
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

func parseSensitiveEvents(raw []byte) ([]map[string]any, []string, bool, error) {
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
				return nil, nil, false, fmt.Errorf("scan buffered stream: %w", err)
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, false, fmt.Errorf("scan buffered stream: %w", err)
	}
	if err := flush(); err != nil {
		return nil, nil, false, fmt.Errorf("scan buffered stream: %w", err)
	}
	if len(events) == 0 {
		return nil, nil, false, errors.New("empty stream")
	}
	return events, names, done, nil
}

type streamField struct {
	set   func(any)
	group string
}
type streamFields struct {
	joined map[string]string
	fields []streamField
}

func (f *streamFields) add(path, text string, set func(any)) {
	f.joined[path] += text
	f.fields = append(f.fields, streamField{set: set, group: path})
}

func (f *streamFields) walk(value any, path string) {
	switch value := value.(type) {
	case map[string]any:
		f.object(value, path)
	case []any:
		f.array(value, path)
	}
}

func (f *streamFields) object(value map[string]any, path string) {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if path == "" && (key == streamIDField || key == streamModelField || key == streamObjectField) {
			continue
		}
		child := value[key]
		fieldPath := path + "/" + key
		set := func(replacement any) { value[key] = replacement }
		switch child := child.(type) {
		case string:
			f.add(fieldPath, child, set)
		case json.Number:
			if key != "index" && key != "created" && key != "output_index" && key != "content_index" {
				f.add(fieldPath, child.String(), set)
			}
		default:
			f.walk(child, fieldPath)
		}
	}
}

func streamIndex(value any, fallback int) int {
	obj, ok := value.(map[string]any)
	if !ok {
		return fallback
	}
	number, ok := obj["index"].(json.Number)
	if !ok {
		return fallback
	}
	index, err := number.Int64()
	if err != nil || index < 0 || index > 1024 {
		return fallback
	}
	return int(index)
}

func (f *streamFields) array(value []any, path string) {
	for i, child := range value {
		fieldPath := fmt.Sprintf("%s/%d", path, streamIndex(child, i))
		set := func(replacement any) { value[i] = replacement }
		switch child := child.(type) {
		case string:
			f.add(fieldPath, child, set)
		case json.Number:
			f.add(fieldPath, child.String(), set)
		default:
			f.walk(child, fieldPath)
		}
	}
}

func (f *streamFields) apply(masked map[string]string) {
	seen := map[string]bool{}
	for _, field := range f.fields {
		if f.joined[field.group] == masked[field.group] {
			continue
		}
		if !seen[field.group] {
			field.set(masked[field.group])
			seen[field.group] = true
		} else {
			field.set("")
		}
	}
}

const (
	streamModelField  = "model"
	streamIDField     = "id"
	streamObjectField = "object"
)
