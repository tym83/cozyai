package aisystem

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"reflect"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// monitor schedules recurring safety evaluations without requiring a canary or
// creating rollback requests. Namespace checks retain organization isolation.
func (r *ScheduleReconciler) monitorSafety(ctx context.Context, s *api.EvaluationSchedule) (ctrl.Result, error) {
	tenant := "tenant-" + s.Spec.Organization
	if s.Namespace != tenant && s.Namespace != tenant+"-nonprod" && s.Namespace != tenant+"-prod" {
		return r.scheduleStatus(ctx, s, false, "OrganizationMismatch", "monitor must belong to its organization tenant")
	}
	if s.Spec.Suspended {
		return r.scheduleStatus(ctx, s, true, "Suspended", "monitor is suspended by its owner")
	}
	if s.Spec.Template.Suite.Kind != "safety" || (s.Spec.Template.Suite.Engine != "garak" && s.Spec.Template.Suite.Engine != "pyrit") {
		return r.scheduleStatus(ctx, s, false, "InvalidSuite", "monitor requires a garak or PyRIT safety suite")
	}
	if s.Spec.Interval.Duration < time.Minute {
		return r.scheduleStatus(ctx, s, false, "InvalidInterval", "interval must be at least one minute")
	}
	ceiling := int32(1)
	if s.Spec.MaxFailurePercent != nil {
		ceiling = *s.Spec.MaxFailurePercent
	}
	if ceiling < 0 || ceiling > 100 {
		return r.scheduleStatus(ctx, s, false, "InvalidThreshold", "failure threshold must be between zero and 100 percent")
	}
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	if s.Status.LastEvaluation != "" {
		var e api.Evaluation
		if err := r.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.Status.LastEvaluation}, &e); err != nil {
			return ctrl.Result{}, err
		}
		if !reflect.DeepEqual(e.Spec, s.Spec.Template) {
			s.Status.LastEvaluation = ""
			s.Status.LastScheduledAt = nil
			return r.scheduleStatus(ctx, s, false, "TemplateChanged", "new safety inputs require a new evaluation")
		}
		if e.Status.Phase != "Complete" && e.Status.Phase != "Failed" {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		value, ok := e.Status.Scores["failure_rate"]
		attempts := e.Status.Scores["attempts"]
		healthy := e.Status.Phase == "Complete" && ok && !math.IsNaN(value) && value >= 0 && value <= float64(ceiling)/100 && attempts >= 1
		status, reason, message := metav1.ConditionFalse, "SafetyThresholdExceeded", "last evaluation failed or exceeded its absolute safety threshold"
		if healthy {
			status, reason, message = metav1.ConditionTrue, "SafetyPassed", "last evaluation is within its absolute safety threshold"
		}
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: "Healthy", Status: status, Reason: reason, Message: message, ObservedGeneration: s.Generation})
	}
	if s.Status.LastScheduledAt != nil {
		due := s.Status.LastScheduledAt.Add(s.Spec.Interval.Duration)
		if now.Before(due) {
			result, err := r.scheduleStatus(ctx, s, true, "Monitoring", "waiting for the next safety evaluation")
			result.RequeueAfter = due.Sub(now)
			return result, err
		}
	}
	slot := now.Unix() / int64(s.Spec.Interval.Duration.Seconds())
	identity := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%d", s.Namespace, s.Name, s.UID, s.Generation, slot)))
	name := fmt.Sprintf("scheduled-%x", identity[:16])
	e := &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{api.LabelAISystem: s.Spec.Template.AISystem}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "EvaluationSchedule", Name: s.Name, UID: s.UID, Controller: ptr(true)}}}, Spec: s.Spec.Template}
	if err := r.Create(ctx, e); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	s.Status.LastEvaluation = name
	s.Status.LastScheduledAt = ptr(metav1.NewTime(now))
	result, err := r.scheduleStatus(ctx, s, true, "Scheduled", "periodic safety evaluation scheduled")
	result.RequeueAfter = 10 * time.Second
	return result, err
}
