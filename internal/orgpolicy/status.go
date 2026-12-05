package orgpolicy

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
)

// Acknowledge is called only by the running gateway. Admission reads directly
// from the API server, so replicas cannot continue admitting an older generation.
// A resourceVersion precondition prevents acknowledging a concurrent spec update.
func (e *Evaluator) Acknowledge(ctx context.Context, c client.Client) error {
	var list ai.AIOrganizationPolicyList
	if err := c.List(ctx, &list); err != nil {
		return err
	}
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.DedicatedGateway != (e.Tenant != "") || (e.Tenant != "" && e.Tenant != p.Namespace) {
			continue
		}
		_, err := e.Load(ctx, p.Namespace)
		if err == nil && e.RuntimeCheck != nil {
			err = e.RuntimeCheck(ctx, p)
		}
		status, reason, message := metav1.ConditionTrue, "GatewayLoaded", "Gateway loaded this generation; admission reads current policy on every request"
		if err != nil {
			status, reason, message = metav1.ConditionFalse, "PolicyUnavailable", "Gateway cannot enforce this policy"
		}
		old := meta.FindStatusCondition(p.Status.Conditions, "Enforced")
		if old != nil && old.ObservedGeneration == p.Generation && old.Status == status && p.Status.ObservedGeneration == p.Generation {
			continue
		}
		p.Status.ObservedGeneration = p.Generation
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: "Enforced", Status: status, Reason: reason, Message: message, ObservedGeneration: p.Generation})
		if err := c.Status().Update(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// Run periodically acknowledges generations loaded by this gateway.
func (e *Evaluator) Run(ctx context.Context, c client.Client, onError func(error)) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if err := e.Acknowledge(ctx, c); err != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
