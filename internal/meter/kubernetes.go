package meter

import (
	"context"
	"errors"
	"fmt"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/recorder"
)

type Kubernetes struct {
	Client   client.Client
	Recorder recorder.EventRecorder
}

func (k *Kubernetes) Policy(ctx context.Context, tenant string) (*api.UsagePolicy, error) {
	p := &api.UsagePolicy{}
	err := k.Client.Get(ctx, types.NamespacedName{Namespace: tenant, Name: "default"}, p)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return p, err
}
func (k *Kubernetes) Rates(ctx context.Context) (*rating.Book, error) {
	var list api.RateCardList
	if err := k.Client.List(ctx, &list); err != nil {
		return nil, err
	}
	return rating.NewBook(list.Items)
}

// Workloads projects runtime suspension onto annotations owned by the meter.
// Specs, including GitOps-owned specs, are never edited. The controller owns
// product-specific draining/deletion and reports Suspended=True on completion.
func (k *Kubernetes) Workloads(ctx context.Context, tenant string, state api.UsageState) (bool, error) {
	lists := []client.ObjectList{&api.GPUPodList{}, &api.ServerlessEndpointList{}, &api.InferenceEndpointList{}, &api.SandboxPoolList{}, &api.AITrainingJobList{}}
	complete := true
	for _, list := range lists {
		if err := k.Client.List(ctx, list, client.InNamespace(tenant)); err != nil {
			return false, err
		}
		objects, err := meta.ExtractList(list)
		if err != nil {
			return false, err
		}
		for _, obj := range objects {
			o, ok := obj.(client.Object)
			if !ok {
				return false, fmt.Errorf("invalid workload object")
			}
			before := o.DeepCopyObject().(client.Object)
			annotations := o.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			// Block-new must not stop already running workloads. It is enforced by
			// admission/store state; only suspend projects the stop annotation.
			desired := ""
			if state == api.UsageSuspended {
				desired = string(state)
			}
			if annotations[api.AnnotationUsageSuspended] != desired {
				if desired == "" {
					delete(annotations, api.AnnotationUsageSuspended)
				} else {
					annotations[api.AnnotationUsageSuspended] = desired
				}
				o.SetAnnotations(annotations)
				if err = k.Client.Patch(ctx, o, client.MergeFrom(before), client.FieldOwner(api.FieldManagerMeter)); err != nil {
					return false, err
				}
				complete = false
			}
			if state == api.UsageSuspended {
				var conditions []metav1.Condition
				switch v := o.(type) {
				case *api.GPUPod:
					conditions = v.Status.Conditions
				case *api.ServerlessEndpoint:
					conditions = v.Status.Conditions
				case *api.InferenceEndpoint:
					conditions = v.Status.Conditions
				case *api.AITrainingJob:
					conditions = v.Status.Conditions
				case *api.SandboxPool:
					conditions = v.Status.Conditions
				}
				c := meta.FindStatusCondition(conditions, api.ConditionSuspended)
				if c == nil || c.Status != metav1.ConditionTrue || c.Reason != api.ReasonUsagePolicy {
					complete = false
				}
			}
		}
	}
	return complete, nil
}

// Enforce runs under the meter leader lease. Admission is blocked durably before
// changing workloads; resume removes stop annotations before reopening admission.
func (s *Service) Enforce(ctx context.Context, k *Kubernetes, now time.Time) error {
	var policies api.UsagePolicyList
	if err := k.Client.List(ctx, &policies); err != nil {
		return err
	}
	var errs []error
	for i := range policies.Items {
		p := &policies.Items[i]
		if p.Name != "default" {
			continue
		}
		if err := s.enforcePolicy(ctx, k, p, now); err != nil {
			errs = append(errs, fmt.Errorf("policy %s: %w", p.Namespace, err))
		}
	}
	return errors.Join(errs...)
}
func (s *Service) enforcePolicy(ctx context.Context, k *Kubernetes, p *api.UsagePolicy, now time.Time) error {
	if err := s.Store.SetCreditLimit(ctx, p.Namespace, p.Spec.Currency, store.Decimal(rating.Format(amount(p.Spec.CreditLimit)))); err != nil {
		return err
	}
	available, burn, err := s.Available(ctx, p.Namespace, now)
	if err != nil {
		return err
	}
	period := api.BudgetPeriod("month")
	if p.Spec.Budget != nil {
		period = p.Spec.Budget.Period
	}
	start := PeriodStart(period, now)
	spent, err := s.Store.SumCharges(ctx, p.Namespace, start, now)
	if err != nil {
		return err
	}
	spentRat, err := rating.ParseDecimal(string(spent))
	if err != nil {
		return err
	}
	balanceNow, err := s.Store.Get(ctx, p.Namespace)
	if err != nil {
		return err
	}
	settledAvailable := rating.Sum(rating.MustDecimal(string(balanceNow.Balance)), rating.MustDecimal(string(balanceNow.CreditLimit)))
	spentRat.Add(spentRat, settledAvailable.Sub(settledAvailable, available))
	old, err := s.Store.GetTenantState(ctx, p.Namespace)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	decision := Evaluate(p.Spec, PolicyInput{Available: available, Spent: spentRat, Current: api.UsageState(old.State)})
	next := store.TenantUsageState{Tenant: p.Namespace, State: string(decision.State), ActiveThreshold: decision.Threshold, Since: old.Since}
	if next.State != old.State || next.Since.IsZero() {
		next.Since = now
	}
	if severity(decision.State) >= severity(api.UsageBlocked) {
		if err = s.Store.SetTenantState(ctx, next); err != nil {
			return err
		}
	}
	stopped, err := k.Workloads(ctx, p.Namespace, decision.State)
	if err != nil {
		return err
	}
	next.WorkloadsStopped = decision.State == api.UsageSuspended && stopped
	if err = s.Store.SetTenantState(ctx, next); err != nil {
		return err
	}
	if old.State != next.State && k.Recorder != nil {
		k.Recorder.Eventf(p, nil, "Normal", "UsagePolicyTransition", "Evaluate", "State %s, threshold %s", next.State, next.ActiveThreshold)
	}
	balance, err := s.Store.Get(ctx, p.Namespace)
	if err != nil {
		return err
	}
	before := p.DeepCopy()
	p.Status.State = decision.State
	p.Status.ActiveThreshold = decision.Threshold
	p.Status.Balance = string(balance.Balance)
	p.Status.Spent = string(spent)
	p.Status.ProjectedBurnPerHour = rating.Format(burn)
	p.Status.PeriodStart = &metav1.Time{Time: start}
	p.Status.EvaluatedAt = &metav1.Time{Time: now}
	p.Status.ObservedGeneration = p.Generation
	condition := metav1.Condition{Type: "Enforced", Status: metav1.ConditionTrue, Reason: "PolicyApplied", Message: "Admission and workload annotations are synchronized", ObservedGeneration: p.Generation, LastTransitionTime: metav1.NewTime(now)}
	if decision.State == api.UsageSuspended && !stopped {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "WorkloadsStopping"
		condition.Message = "Waiting for controller suspension acknowledgements"
	}
	meta.SetStatusCondition(&p.Status.Conditions, condition)
	return k.Client.Status().Patch(ctx, p, client.MergeFrom(before), client.FieldOwner(api.FieldManagerMeter))
}
