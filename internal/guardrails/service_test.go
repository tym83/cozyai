package guardrails

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	gatewayrails "github.com/tym83/cozyai/internal/gateway/guardrails"
)

type inspectorFunc func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error)

func (f inspectorFunc) Inspect(c context.Context, r Request, p ai.AIGuardrailsSpec) (Decision, error) {
	return f(c, r, p)
}

type recorder struct {
	actions []string
	err     error
}

func (r *recorder) Record(_ context.Context, _ Request, _ ai.AIGuardrails, a string) error {
	r.actions = append(r.actions, a)
	return r.err
}

func policies(t *testing.T, tier string, extra ...*ai.AIGuardrails) KubernetesPolicies {
	t.Helper()
	s := runtime.NewScheme()
	_ = ai.AddToScheme(s)
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(&ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "bank", Namespace: "tenant-a"}, Spec: ai.AIGuardrailsSpec{Model: "model", Tier: tier, TimeoutMillis: 50}})
	for _, p := range extra {
		b.WithObjects(p)
	}
	return KubernetesPolicies{Reader: b.Build()}
}

func TestPolicyIsolationAndAmbiguity(t *testing.T) {
	p := policies(t, "prod")
	if _, err := p.Resolve(t.Context(), "tenant-b", "model"); err == nil {
		t.Fatal("cross tenant policy")
	}
	if _, err := p.Resolve(t.Context(), "tenant-a", "other"); err == nil {
		t.Fatal("missing policy")
	}
	p = policies(t, "prod", &ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "duplicate", Namespace: "tenant-a"}, Spec: ai.AIGuardrailsSpec{Model: "model", Tier: "nonprod"}})
	if _, err := p.Resolve(t.Context(), "tenant-a", "model"); err == nil {
		t.Fatal("ambiguous policy")
	}
}

func TestFailureModesRequireAudit(t *testing.T) {
	for _, tc := range []struct {
		tier                          string
		auditFail, timeout, wantError bool
		action                        string
	}{
		{"prod", false, false, true, "filter.failure.closed"}, {"nonprod", false, false, false, "filter.failure.open"}, {"nonprod", true, false, true, "filter.failure.open"}, {"prod", false, true, true, "filter.failure.closed"},
	} {
		t.Run(tc.tier+tc.action, func(t *testing.T) {
			a := &recorder{}
			if tc.auditFail {
				a.err = errors.New("disk unavailable")
			}
			s := Service{Policies: policies(t, tc.tier), Recorder: a, Inspector: inspectorFunc(func(ctx context.Context, _ Request, _ ai.AIGuardrailsSpec) (Decision, error) {
				if tc.timeout {
					<-ctx.Done()
				}
				return Decision{}, errors.New("offline")
			})}
			d, err := s.Check(t.Context(), Request{Phase: "pre", Tenant: "tenant-a", Model: "model", Body: json.RawMessage(`{"text":"test"}`)})
			if (err != nil) != tc.wantError || len(a.actions) != 1 || a.actions[0] != tc.action {
				t.Fatalf("decision=%+v err=%v audit=%v", d, err, a.actions)
			}
			if !tc.wantError && d.Action != "allow" {
				t.Fatal(d)
			}
		})
	}
}

func TestHTTPValidationAndDecisions(t *testing.T) {
	s := Service{Policies: policies(t, "prod"), Recorder: &recorder{}, Inspector: inspectorFunc(func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error) {
		return Decision{Action: "mask", Body: json.RawMessage(`{"text":"[REDACTED]"}`)}, nil
	})}
	for _, body := range []string{`{}`, `{"phase":"pre","tenant":"tenant-a","model":"model","body":{}} {}`, `{"phase":"pre","tenant":"tenant-a","model":"model","body":{},"tier":"nonprod"}`} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/guardrails/v1/check", strings.NewReader(body)))
		if w.Code == 200 {
			t.Fatalf("accepted %s", body)
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/guardrails/v1/check", strings.NewReader(`{"phase":"pre","tenant":"tenant-a","model":"model","body":{"text":"sensitive"}}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "REDACTED") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestOrganizationNamedPolicyAndFailureMode(t *testing.T) {
	for _, mode := range []string{"open", "closed"} {
		t.Run(mode, func(t *testing.T) {
			source := policies(t, "nonprod")
			cl := source.Reader.(client.Client)
			organization := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a"}, Spec: ai.AIOrganizationPolicySpec{Guardrails: &ai.OrganizationGuardrails{Policy: "bank", FailMode: mode}, ContentLogging: "off"}}
			if err := cl.Create(t.Context(), organization); err != nil {
				t.Fatal(err)
			}
			log := &recorder{}
			svc := Service{Policies: source, Recorder: log, Inspector: inspectorFunc(func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error) {
				return Decision{}, errors.New("offline")
			})}
			// The requested model deliberately differs from the legacy model binding.
			_, err := svc.Check(t.Context(), Request{Phase: "pre", Tenant: "tenant-a", Model: "another-model", Body: json.RawMessage(`{}`)})
			if (err == nil) != (mode == "open") {
				t.Fatal(err)
			}
			if len(log.actions) != 1 || log.actions[0] != "filter.failure."+mode {
				t.Fatal(log.actions)
			}
			organization.Spec.Guardrails.Policy = "absent"
			_ = cl.Update(t.Context(), organization)
			if _, err := source.Resolve(t.Context(), "tenant-a", "model"); err == nil {
				t.Fatal("missing reference fell back to legacy binding")
			}
		})
	}
}

func TestAgentPhasesRemainClosedInNonprod(t *testing.T) {
	for phase, scan := range map[string]string{"agent_prompt": "pre", "external_egress": "pre", "tool_arguments": "pre", "tool_result": "retrieval", "agent_result": "post"} {
		t.Run(phase, func(t *testing.T) {
			audit := &recorder{}
			service := Service{Policies: policies(t, "nonprod"), Recorder: audit, Inspector: inspectorFunc(func(_ context.Context, request Request, _ ai.AIGuardrailsSpec) (Decision, error) {
				if request.Phase != scan || !request.Strict {
					t.Fatalf("wrong agent inspection: %+v", request)
				}
				return Decision{}, errors.New("worker unavailable")
			})}
			_, err := service.Check(t.Context(), Request{Phase: phase, Tenant: "tenant-a", Model: "model", Body: json.RawMessage(`{}`)})
			if err == nil || len(audit.actions) != 1 || audit.actions[0] != "filter.failure.closed" {
				t.Fatal("agent failure opened", err, audit.actions)
			}
		})
	}
	audit := &recorder{}
	service := Service{Policies: policies(t, "nonprod"), Recorder: audit, Inspector: inspectorFunc(func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error) {
		t.Fatal("grounding incorrectly delegated to injection classifier")
		return Decision{}, nil
	})}
	if _, err := service.Check(t.Context(), Request{Phase: "rag_grounding", Tenant: "tenant-a", Model: "model", Body: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("unsupported grounding accepted")
	}
}

func TestStrictNonprodRequestClosesOnInspectionFailure(t *testing.T) {
	audit := &recorder{}
	service := Service{Policies: policies(t, "nonprod"), Recorder: audit, Inspector: inspectorFunc(func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error) {
		return Decision{}, errors.New("worker unavailable")
	})}
	if _, err := service.Check(t.Context(), Request{Strict: true, Phase: "pre", Tenant: "tenant-a", Model: "model", Body: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("strict request opened")
	}
}

func TestStrictWireContract(t *testing.T) {
	audit := &recorder{}
	service := &Service{Policies: policies(t, "nonprod"), Recorder: audit, Inspector: inspectorFunc(func(context.Context, Request, ai.AIGuardrailsSpec) (Decision, error) {
		return Decision{}, errors.New("worker unavailable")
	})}
	server := httptest.NewServer(service)
	defer server.Close()
	hook := gatewayrails.HTTP{URL: server.URL + "/internal/guardrails/v1/check", Failure: func(context.Context, gatewayrails.Request, error) (gatewayrails.Decision, error) {
		t.Fatal("strict transport used nonprod fallback")
		return gatewayrails.Decision{}, nil
	}}
	for _, strict := range []bool{true, false} {
		decision, err := hook.Check(t.Context(), gatewayrails.Request{Strict: strict, Phase: "pre", Tenant: "tenant-a", Model: "model", Body: json.RawMessage(`{}`)})
		if strict && err == nil {
			t.Fatal("strict wire request opened")
		}
		if !strict && (err != nil || decision.Action != "allow") {
			t.Fatal("nonprod policy changed", err)
		}
	}
	if len(audit.actions) != 2 || audit.actions[0] != "filter.failure.closed" || audit.actions[1] != "filter.failure.open" {
		t.Fatal(audit.actions)
	}
}
