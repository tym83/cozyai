package aisystem

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"reflect"
	"time"

	"go.opentelemetry.io/otel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

type ScheduleReconciler struct {
	client.Client
	Now func() time.Time
}

// Regressed compares relative change. A zero baseline tolerates no movement
// in the worse direction; equality at the configured threshold is accepted.
func Regressed(baseline, current float64, percent int32, lower bool) bool {
	delta := baseline - current
	if lower {
		delta = -delta
	}
	return delta > math.Abs(baseline)*float64(percent)/100
}

func (r *ScheduleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, span := otel.Tracer("cozyai").Start(ctx, "aisystem.operation")
	defer span.End()
	var s api.EvaluationSchedule
	if err := r.Get(ctx, req.NamespacedName, &s); err != nil {
		if apierrors.IsNotFound(err) {
			monitoringAlert.DeleteLabelValues(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if s.Spec.Mode == "monitor" {
		return r.monitor(ctx, &s)
	}
	if s.Spec.Monitoring != nil {
		monitoringAlert.WithLabelValues(s.Namespace, s.Name).Set(1)
	}
	if s.Namespace != "tenant-"+s.Spec.Organization+"-prod" {
		return r.scheduleStatus(ctx, &s, false, "OrganizationMismatch", "rollback schedules must belong to the organization's production tier")
	}
	if s.Spec.Monitoring != nil {
		return r.monitorRisk(ctx, &s)
	}
	if s.Spec.Suspended {
		return r.scheduleStatus(ctx, &s, true, "Suspended", "schedule is suspended by its owner")
	}
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	if s.Spec.Interval.Duration < time.Minute {
		return r.scheduleStatus(ctx, &s, false, "InvalidInterval", "interval must be at least one minute")
	}
	var baseline api.Evaluation
	if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.Baseline}, &baseline); err != nil {
		return ctrl.Result{}, err
	}
	if baseline.Status.Phase != "Complete" || baseline.Spec.Endpoint != s.Spec.Template.Endpoint || !reflect.DeepEqual(baseline.Spec.Suite, s.Spec.Template.Suite) {
		return r.scheduleStatus(ctx, &s, false, "InvalidBaseline", "baseline must be complete for the same endpoint and exact suite")
	}
	var ep api.InferenceEndpoint
	if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.Template.Endpoint}, &ep); err != nil {
		return ctrl.Result{}, err
	}
	canary, prod := false, false
	for _, v := range ep.Spec.Revisions {
		if v.Name == s.Spec.Template.Revision && v.Digest == s.Spec.Template.Digest && v.Weight > 0 && v.Weight < 50 {
			canary = true
		}
		if v.Name == baseline.Spec.Revision && v.Digest == baseline.Spec.Digest && v.Weight >= 50 {
			prod = true
		}
	}
	if !canary || !prod || s.Spec.Template.Revision == baseline.Spec.Revision {
		return r.scheduleStatus(ctx, &s, false, "NotCanary", "schedule requires a live canary and matching production baseline")
	}
	if s.Status.LastEvaluation != "" {
		var e api.Evaluation
		if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Status.LastEvaluation}, &e); err != nil {
			return ctrl.Result{}, err
		}
		if !reflect.DeepEqual(e.Spec, s.Spec.Template) {
			s.Status.LastEvaluation = ""
			s.Status.LastScheduledAt = nil
			return r.scheduleStatus(ctx, &s, false, "TemplateChanged", "a new template needs a new evaluation")
		}
		if e.Status.Phase != "Complete" && e.Status.Phase != "Failed" {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		if e.Status.Phase == "Complete" {
			b, bok := baseline.Status.Scores[s.Spec.Metric]
			v, vok := e.Status.Scores[s.Spec.Metric]
			if !bok || !vok {
				return r.scheduleStatus(ctx, &s, false, "MissingMetric", "comparison requires the configured metric in both evaluations")
			}
			if Regressed(b, v, s.Spec.MaxRegressionPercent, s.Spec.LowerIsBetter) {
				cr := RollbackRequest(&s, &baseline, &e, b, v)
				if err := r.Create(ctx, cr); err != nil && !apierrors.IsAlreadyExists(err) {
					return ctrl.Result{}, err
				}
				s.Status.RollbackRequest = cr.GetName()
				return r.scheduleStatus(ctx, &s, false, "RollbackRequested", fmt.Sprintf("%s: production=%g canary=%g threshold=%d%%", s.Spec.Metric, b, v, s.Spec.MaxRegressionPercent))
			}
		}
	}
	if s.Status.LastScheduledAt != nil {
		due := s.Status.LastScheduledAt.Add(s.Spec.Interval.Duration)
		if now.Before(due) {
			return ctrl.Result{RequeueAfter: due.Sub(now)}, nil
		}
	}
	// Deterministic time slot survives a crash between Create and status update.
	slot := now.Unix() / int64(s.Spec.Interval.Duration.Seconds())
	identity := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%d", s.Namespace, s.Name, s.UID, s.Generation, slot)))
	name := fmt.Sprintf("scheduled-%x", identity[:16])
	e := &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{api.LabelAISystem: s.Spec.Template.AISystem}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "EvaluationSchedule", Name: s.Name, UID: s.UID, Controller: ptr(true)}}}, Spec: s.Spec.Template}
	if err := r.Create(ctx, e); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	s.Status.LastEvaluation = name
	s.Status.LastScheduledAt = ptr(metav1.NewTime(now))
	return r.scheduleStatus(ctx, &s, true, "Scheduled", "canary evaluation scheduled")
}

func (r *ScheduleReconciler) scheduleStatus(ctx context.Context, s *api.EvaluationSchedule, ready bool, reason, message string) (ctrl.Result, error) {
	s.Status.ObservedGeneration = s.Generation
	condition(&s.Status.Conditions, s.Generation, ready, reason, message)
	result := ctrl.Result{RequeueAfter: 30 * time.Second}
	// Avoid a status-write feedback loop: status updates also enqueue this object.
	var current api.EvaluationSchedule
	if err := r.Get(ctx, client.ObjectKeyFromObject(s), &current); err != nil {
		return result, err
	}
	if reflect.DeepEqual(current.Status, s.Status) {
		return result, nil
	}
	return result, r.Status().Update(ctx, s)
}

// RollbackRequest only asks AEP to change weights. AEP owns authorization,
// previously-in-production checks, approval and application of the request.
func RollbackRequest(s *api.EvaluationSchedule, baseline, current *api.Evaluation, b, v float64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ChangeRequest",
		"metadata": map[string]any{"name": "rollback-" + jobName(current), "namespace": "tenant-" + s.Spec.Organization},
		"spec":     map[string]any{"organization": s.Spec.Organization, "operation": "model-rollback", "model": "standard", "target": map[string]any{"kind": "AI", "name": s.Spec.Template.Endpoint, "environment": "prod"}, "desired": map[string]any{"namespace": s.Namespace, "endpoint": s.Spec.Template.Endpoint, "revision": baseline.Spec.Revision, "digest": baseline.Spec.Digest, "evaluation": current.Name, "baselineEvaluation": baseline.Name}, "requester": "system:serviceaccount:cozy-ai:cozyai-controller", "justification": fmt.Sprintf("Canary regression: %s production=%g canary=%g exceeds %d%%", s.Spec.Metric, b, v, s.Spec.MaxRegressionPercent)},
	}}
}
