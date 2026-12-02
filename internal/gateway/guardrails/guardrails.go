// Package guardrails implements the policy-controlled HTTP content filter hook.
package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

type Request struct {
	Phase  string          `json:"phase"`
	Tenant string          `json:"tenant"`
	Model  string          `json:"model"`
	Body   json.RawMessage `json:"body"`
}
type Decision struct {
	Action string          `json:"action"`
	Body   json.RawMessage `json:"body,omitempty"`
}
type Hook interface {
	Check(context.Context, Request) (Decision, error)
}
type HTTP struct {
	URL      string
	Client   *http.Client
	Timeout  time.Duration
	FailOpen bool
}

var ErrBlocked = errors.New("content blocked by policy")

func (h *HTTP) Check(ctx context.Context, r Request) (Decision, error) {
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, err := json.Marshal(r)
	if err != nil {
		return Decision{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(b))
	if err != nil {
		return h.failure(err)
	}
	req.Header.Set("Content-Type", "application/json")
	c := h.Client
	if c == nil {
		c = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := c.Do(req)
	if err != nil {
		return h.failure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return h.failure(errors.New("guardrails returned non-200 status"))
	}
	var d Decision
	if err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&d); err != nil {
		return h.failure(err)
	}
	switch d.Action {
	case "allow":
		return d, nil
	case "block":
		return d, ErrBlocked
	case "mask":
		if json.Valid(d.Body) {
			return d, nil
		}
	}
	return h.failure(errors.New("invalid guardrails decision"))
}
func (h *HTTP) failure(err error) (Decision, error) {
	if h.FailOpen {
		return Decision{Action: "allow"}, nil
	}
	return Decision{}, err
}
