// Package guardrails implements the policy-controlled HTTP content filter hook.
package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type Request struct {
	Strict bool            `json:"strict,omitempty"`
	Phase  string          `json:"phase"`
	Tenant string          `json:"tenant"`
	Model  string          `json:"model"`
	Body   json.RawMessage `json:"body"`
}
type Decision struct {
	PolicyUID        string          `json:"policyUID,omitempty"`
	PolicyGeneration int64           `json:"policyGeneration,omitempty"`
	Action           string          `json:"action"`
	Body             json.RawMessage `json:"body,omitempty"`
	StreamMillis     int             `json:"streamMillis,omitempty"`
}
type Hook interface {
	Check(context.Context, Request) (Decision, error)
}
type HTTP struct {
	URL       string
	Client    *http.Client
	Timeout   time.Duration
	TokenFile string
	Failure   func(context.Context, Request, error) (Decision, error)
}

var ErrBlocked = errors.New("content blocked by policy")

func (h *HTTP) Check(ctx context.Context, r Request) (Decision, error) {
	callerContext := ctx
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
		return h.failure(callerContext, r, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if h.TokenFile != "" {
		token, err := os.ReadFile(h.TokenFile)
		if err != nil {
			return h.failure(callerContext, r, err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	c := h.Client
	if c == nil {
		c = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := c.Do(req)
	if err != nil {
		return h.failure(callerContext, r, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return h.failure(callerContext, r, errors.New("guardrails returned non-200 status"))
	}
	var d Decision
	if err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&d); err != nil {
		return h.failure(callerContext, r, err)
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
	return h.failure(callerContext, r, errors.New("invalid guardrails decision"))
}

func (h *HTTP) failure(ctx context.Context, r Request, err error) (Decision, error) {
	if !r.Strict && h.Failure != nil {
		return h.Failure(ctx, r, err)
	}
	return Decision{}, err
}

// StreamBudget returns the sensitive-response buffering deadline.
func (h *HTTP) StreamBudget(ctx context.Context, tenant, model string) (time.Duration, error) {
	d, err := h.Check(ctx, Request{Phase: "policy", Tenant: tenant, Model: model, Body: json.RawMessage(`{}`)})
	if err != nil {
		return 0, err
	}
	if d.StreamMillis < 100 || d.StreamMillis > 30000 {
		return 5 * time.Second, nil
	}
	return time.Duration(d.StreamMillis) * time.Millisecond, nil
}
