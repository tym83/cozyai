package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Decision returns the inspection action and optional masked body.
type Decision struct {
	PolicyUID        string          `json:"policyUID,omitempty"`
	PolicyGeneration int64           `json:"policyGeneration,omitempty"`
	Action           string          `json:"action"`
	Body             json.RawMessage `json:"body,omitempty"`
	StreamMillis     int             `json:"streamMillis,omitempty"`
}

// Inspector inspects structured content under a resolved policy.
type Inspector interface {
	Inspect(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error)
}

// Recorder durably records policy decisions without leaking content to audit.
type Recorder interface {
	Record(context.Context, Request, ai.AIGuardrails, string) error
}

// Service combines tenant policy, inspection and durable content recording.
type Service struct {
	Policies  PolicySource
	Inspector Inspector
	Recorder  Recorder
}

// Check applies inspection and tier failure policy before recording the decision.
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
	if inspection.Phase != "pre" && inspection.Phase != "post" && inspection.Phase != "retrieval" && inspection.Phase != "stream" && inspection.Phase != "policy" {
		return Decision{}, errors.New("invalid phase")
	}
	if !json.Valid(r.Body) {
		return Decision{}, errors.New("invalid body")
	}
	var p ai.AIGuardrails
	var organization *ai.AIOrganizationPolicy
	var err error
	if source, ok := s.Policies.(interface {
		ResolveSnapshot(context.Context, string, string) (ai.AIGuardrails, *ai.AIOrganizationPolicy, error)
	}); ok {
		p, organization, err = source.ResolveSnapshot(ctx, r.Tenant, r.Model)
	} else {
		p, err = s.Policies.Resolve(ctx, r.Tenant, r.Model)
	}
	if err != nil {
		return Decision{}, fmt.Errorf("service operation: %w", err)
	}
	failOpen := p.Spec.Tier == tierNonprod
	if organization != nil {
		failOpen = organization.Spec.Guardrails != nil && organization.Spec.Guardrails.FailMode == "open"
	}
	if r.Phase == "policy" {
		return organizationDecision(Decision{Action: actionAllow, StreamMillis: p.Spec.StreamMillis}, organization), nil
	}

	d, action, err := s.inspect(ctx, inspection, p)
	if err != nil {
		action = "filter.failure.closed"
		if failOpen && !r.Strict {
			action = "filter.failure.open"
			d = Decision{Action: actionAllow}
		}
	}
	// Audit/log persistence is mandatory, including failure paths. Its failure
	// never inherits nonprod's inspection fail-open policy.
	var recordErr error
	if recorder, ok := s.Recorder.(interface {
		RecordSnapshot(context.Context, Request, ai.AIGuardrails, *ai.AIOrganizationPolicy, string) error
	}); ok {
		recordErr = recorder.RecordSnapshot(ctx, r, p, organization, action)
	} else {
		recordErr = s.Recorder.Record(ctx, r, p, action)
	}
	if recordErr != nil {
		return Decision{}, fmt.Errorf("record organization inspection: %w", recordErr)
	}
	if err != nil && (!failOpen || r.Strict) {
		return Decision{}, fmt.Errorf("inspect organization request: %w", err)
	}
	return organizationDecision(d, organization), nil
}

func organizationDecision(d Decision, organization *ai.AIOrganizationPolicy) Decision {
	if organization != nil {
		d.PolicyUID = string(organization.UID)
		d.PolicyGeneration = organization.Generation
	}
	return d
}

func (s *Service) inspect(ctx context.Context, inspection Request, p ai.AIGuardrails) (Decision, string, error) {
	ms := p.Spec.TimeoutMillis
	if ms < 50 || ms > 2000 {
		ms = 1000
	}
	inspectCtx, cancel := context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
	d, err := s.Inspector.Inspect(inspectCtx, inspection, p.Spec)
	cancel()
	action := d.Action
	if err == nil && (action != actionAllow && action != "mask" && action != "block" || action == "mask" && !json.Valid(d.Body)) {
		err = errors.New("invalid inspector decision")
	}

	if err != nil {
		return d, action, fmt.Errorf("inspect content: %w", err)
	}
	return d, action, nil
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
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	d, err := s.Check(r.Context(), input)
	if err != nil {
		http.Error(w, "guardrails unavailable", http.StatusServiceUnavailable)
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

// Inspect calls the bounded local inspection worker.
func (w Worker) Inspect(ctx context.Context, r Request, p ai.AIGuardrailsSpec) (Decision, error) {
	b, err := json.Marshal(struct {
		Request Request             `json:"request"`
		Policy  ai.AIGuardrailsSpec `json:"policy"`
	}{r, p})
	if err != nil {
		return Decision{}, fmt.Errorf("service operation: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(b))
	if err != nil {
		return Decision{}, fmt.Errorf("service operation: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		return Decision{}, fmt.Errorf("service operation: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Decision{}, errors.New("inspection unavailable")
	}
	var d Decision
	err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&d)
	if err != nil {
		return Decision{}, fmt.Errorf("decode worker decision: %w", err)
	}
	return d, nil
}
