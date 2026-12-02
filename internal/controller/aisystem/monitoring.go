package aisystem

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/prometheus/client_golang/prometheus"
	api "github.com/tym83/cozyai/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"math"
	"reflect"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"time"
)

var monitoringAlert = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "cozyai_model_monitoring_alert", Help: "One when model monitoring is unhealthy or evidence is unavailable."}, []string{"namespace", "schedule"})

func init() { metrics.Registry.MustRegister(monitoringAlert) }

func monitoringHealth(e *api.Evaluation, t *api.MonitoringThresholds, now time.Time) (bool, string) {
	if e.Status.Phase != "Complete" || e.Status.CompletedAt == nil {
		return false, "complete evaluation evidence is required"
	}
	age := now.Sub(e.Status.CompletedAt.Time)
	if age < 0 || age > time.Duration(t.MaxAgeSeconds)*time.Second {
		return false, "evaluation evidence is stale or future-dated"
	}
	for _, v := range []struct {
		name      string
		threshold float64
		minimum   bool
	}{{"drift", t.MaxDrift, false}, {"quality", t.MinQuality, true}, {"failure_rate", t.MaxFailureRate, false}} {
		score, ok := e.Status.Scores[v.name]
		if !ok || math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 1 {
			return false, "missing or invalid metric: " + v.name
		}
		if (v.minimum && score < v.threshold) || (!v.minimum && score > v.threshold) {
			return false, fmt.Sprintf("%s=%g violates threshold %g", v.name, score, v.threshold)
		}
	}
	return true, "all monitoring thresholds satisfied"
}

func (r *ScheduleReconciler) monitor(ctx context.Context, s *api.EvaluationSchedule) (ctrl.Result, error) {
	// A failed API read must not leave a previously healthy alert gauge behind.
	monitoringAlert.WithLabelValues(s.Namespace, s.Name).Set(1)
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	healthy, message := false, "no evaluation evidence"
	reason := "MonitoringUnavailable"
	pending := false
	if s.Spec.Suspended {
		return r.monitorStatus(ctx, s, false, "MonitoringSuspended", "monitoring is suspended")
	}
	t := s.Spec.Monitoring
	if s.Spec.Interval.Duration < time.Minute || t.MaxAgeSeconds < 60 || s.Spec.Interval.Duration > time.Duration(t.MaxAgeSeconds)*time.Second {
		return r.monitorStatus(ctx, s, false, "InvalidMonitoring", "interval must be between 60 seconds and maximum evidence age")
	}
	var ep api.InferenceEndpoint
	if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.Template.Endpoint}, &ep); err != nil {
		return ctrl.Result{}, err
	}
	live := false
	for _, rev := range ep.Spec.Revisions {
		if rev.Name == s.Spec.Template.Revision && rev.Digest == s.Spec.Template.Digest && rev.Weight > 0 {
			live = true
		}
	}
	if !live {
		return r.monitorStatus(ctx, s, false, "RevisionNotServing", "monitoring must target a serving revision and digest")
	}
	if s.Status.LastEvaluation != "" {
		var e api.Evaluation
		if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Status.LastEvaluation}, &e); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		pending = reflect.DeepEqual(e.Spec, s.Spec.Template) && e.Name != "" && e.Status.Phase != "Complete" && e.Status.Phase != "Failed" && s.Status.LastScheduledAt != nil && now.Sub(s.Status.LastScheduledAt.Time) < time.Hour
		if reflect.DeepEqual(e.Spec, s.Spec.Template) && (e.Status.Phase == "Complete" || e.Status.Phase == "Failed") {
			s.Status.LastMonitoringEvaluation = e.Name
		}
		if s.Status.LastMonitoringEvaluation != "" {
			var evidence api.Evaluation
			if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Status.LastMonitoringEvaluation}, &evidence); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			if reflect.DeepEqual(evidence.Spec, s.Spec.Template) {
				healthy, message = monitoringHealth(&evidence, t, now)
			}
		}
		if healthy {
			reason = "MonitoringHealthy"
		} else {
			reason = "MonitoringBreach"
		}
	}
	if !pending && (s.Status.LastScheduledAt == nil || !now.Before(s.Status.LastScheduledAt.Add(s.Spec.Interval.Duration))) {
		slot := now.Unix() / int64(s.Spec.Interval.Duration.Seconds())
		hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%d", s.Namespace, s.Name, s.UID, s.Generation, slot)))
		name := fmt.Sprintf("monitor-%x", hash[:16])
		e := &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{api.LabelAISystem: s.Spec.Template.AISystem}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "EvaluationSchedule", Name: s.Name, UID: s.UID, Controller: ptr(true)}}}, Spec: s.Spec.Template}
		if err := r.Create(ctx, e); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		s.Status.LastEvaluation = name
		s.Status.LastScheduledAt = ptr(metav1.NewTime(now))
	}
	return r.monitorStatus(ctx, s, healthy, reason, message)
}
func (r *ScheduleReconciler) monitorStatus(ctx context.Context, s *api.EvaluationSchedule, healthy bool, reason, message string) (ctrl.Result, error) {
	status := metav1.ConditionFalse
	value := 1.0
	if healthy {
		status = metav1.ConditionTrue
		value = 0
	}
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: "MonitoringHealthy", Status: status, Reason: reason, Message: message, ObservedGeneration: s.Generation})
	monitoringAlert.WithLabelValues(s.Namespace, s.Name).Set(value)
	return r.scheduleStatus(ctx, s, healthy, reason, message)
}
