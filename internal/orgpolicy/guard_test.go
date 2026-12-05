package orgpolicy

import (
	"context"
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
)

type hookFunc func(context.Context, guardrails.Request) (guardrails.Decision, error)

func (f hookFunc) Check(ctx context.Context, r guardrails.Request) (guardrails.Decision, error) {
	return f(ctx, r)
}

func TestGuardRejectsOldServiceGeneration(t *testing.T) {
	e, p, _, _, _, cl := fixture(t)
	e.GuardrailsEnabled = true
	p.Spec.Guardrails = &ai.OrganizationGuardrails{Policy: "bank", FailMode: "closed"}
	p.UID = "uid"
	_ = cl.Update(t.Context(), p)
	_ = cl.Create(t.Context(), &ai.AIGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "bank", Namespace: p.Namespace}, Spec: ai.AIGuardrailsSpec{AISystem: "app"}})
	_ = cl.Create(t.Context(), &ai.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: p.Namespace, Finalizers: []string{"ai.aenix.io/content-key"}}})
	for _, generation := range []int64{0, 1, 2} {
		guard := Guard{Evaluator: e, Next: hookFunc(func(context.Context, guardrails.Request) (guardrails.Decision, error) {
			return guardrails.Decision{Action: "allow", PolicyUID: "uid", PolicyGeneration: generation}, nil
		})}
		_, err := guard.Check(t.Context(), guardrails.Request{Tenant: p.Namespace, Phase: "pre", Model: "alias", Body: json.RawMessage(`{}`)})
		if (err == nil) != (generation == 1) {
			t.Fatalf("generation %d: %v", generation, err)
		}
	}
	e.RuntimeCheck = func(context.Context, *ai.AIOrganizationPolicy) error { return unavailable() }
	if err := e.Acknowledge(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	_ = cl.Get(t.Context(), client.ObjectKeyFromObject(p), p)
	if len(p.Status.Conditions) != 1 || p.Status.Conditions[0].Status != metav1.ConditionFalse {
		t.Fatal("unloaded service acknowledged", p.Status)
	}
}
