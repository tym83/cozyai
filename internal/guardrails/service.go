package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
)

// Request and Decision deliberately match the gateway's HTTP contract without
// importing a component implementation package.
type Request struct {
	Strict bool            `json:"strict,omitempty"`
	Phase  string          `json:"phase"`
	Tenant string          `json:"tenant"`
	Model  string          `json:"model"`
	Body   json.RawMessage `json:"body"`
}
type Decision struct {
	Action       string          `json:"action"`
	Body         json.RawMessage `json:"body,omitempty"`
	StreamMillis int             `json:"streamMillis,omitempty"`
}
type Inspector interface {
	Inspect(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error)
}
type Recorder interface {
	Record(context.Context, Request, ai.AIGuardrails, string) error
}
type Service struct {
	Policies  PolicySource
	Inspector Inspector
	Recorder  Recorder
}

func (s *Service) Check(ctx context.Context, r Request) (Decision, error) {
	inspection := r
	switch r.Phase {
	case "agent_prompt", "external_egress", "tool_arguments":
		inspection.Phase, r.Strict = "pre", true
	case "tool_result":
		inspection.Phase, r.Strict = "retrieval", true
	case "agent_result":
		inspection.Phase, r.Strict = "post", true
	}
	inspection.Strict = r.Strict
	// rag_grounding requires a separate entailment/grounding checker. Never
	// treat an injection classifier's allow decision as proof of grounding.
	if inspection.Phase != "pre" && inspection.Phase != "post" && inspection.Phase != "retrieval" && inspection.Phase != "stream" && inspection.Phase != "policy" {
		return Decision{}, errors.New("invalid phase")
	}
	if !json.Valid(r.Body) {
		return Decision{}, errors.New("invalid body")
	}
	p, err := s.Policies.Resolve(ctx, r.Tenant, r.Model)
	if err != nil {
		return Decision{}, err
	}
	if r.Phase == "policy" {
		return Decision{Action: "allow", StreamMillis: p.Spec.StreamMillis}, nil
	}
	ms := p.Spec.TimeoutMillis
	if ms < 50 || ms > 2000 {
		ms = 1000
	}
	inspectCtx, cancel := context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
	d, err := s.Inspector.Inspect(inspectCtx, inspection, p.Spec)
	cancel()
	action := d.Action
	if err == nil && (action != "allow" && action != "mask" && action != "block" || action == "mask" && !json.Valid(d.Body)) {
		err = errors.New("invalid inspector decision")
	}
	if err != nil {
		action = "filter.failure.closed"
		if p.Spec.Tier == "nonprod" && !r.Strict {
			action = "filter.failure.open"
			d = Decision{Action: "allow"}
		}
	}
	// Audit/log persistence is mandatory, including failure paths. Its failure
	// never inherits nonprod's inspection fail-open policy.
	if recordErr := s.Recorder.Record(ctx, r, p, action); recordErr != nil {
		return Decision{}, recordErr
	}
	if err != nil && (p.Spec.Tier != "nonprod" || r.Strict) {
		return Decision{}, err
	}
	return d, nil
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/internal/guardrails/v1/check" {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var input Request
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid request", 400)
		return
	}
	d, err := s.Check(r.Context(), input)
	if err != nil {
		http.Error(w, "guardrails unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d)
}

// Worker is a loopback-only CPU worker. External traffic terminates at the
// authenticated Go service; workers never receive keys or logging credentials.
type Worker struct {
	URL    string
	Client *http.Client
}

func (w Worker) Inspect(ctx context.Context, r Request, p ai.AIGuardrailsSpec) (Decision, error) {
	b, err := json.Marshal(struct {
		Request Request             `json:"request"`
		Policy  ai.AIGuardrailsSpec `json:"policy"`
	}{r, p})
	if err != nil {
		return Decision{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", w.URL, bytes.NewReader(b))
	if err != nil {
		return Decision{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		return Decision{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Decision{}, errors.New("inspection unavailable")
	}
	var d Decision
	err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&d)
	return d, err
}
