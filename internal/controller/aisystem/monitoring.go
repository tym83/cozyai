package aisystem

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

const (
	phaseComplete     = "Complete"
	phaseFailed       = "Failed"
	scheduleKind      = "EvaluationSchedule"
	failureRateMetric = "failure_rate"
	safetySuiteKind   = "safety"
	namespaceLabel    = "namespace"
)

var monitoringAlert = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "cozyai_model_monitoring_alert", Help: "One when model monitoring is unhealthy or evidence is unavailable."}, []string{namespaceLabel, "schedule"})

func init() { metrics.Registry.MustRegister(monitoringAlert) }

func monitoringHealth(e *api.Evaluation, t *api.MonitoringThresholds, now time.Time) (bool, string) {
	if e.Status.Phase != phaseComplete || e.Status.CompletedAt == nil {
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
	}{{"drift", t.MaxDrift, false}, {"quality", t.MinQuality, true}, {failureRateMetric, t.MaxFailureRate, false}} {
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

type monitoringObservation struct {
	healthy bool
	reason  string
	message string
}

func (r *ScheduleReconciler) monitorRisk(ctx context.Context, s *api.EvaluationSchedule) (ctrl.Result, error) {
	// A failed API read must not leave a previously healthy alert gauge behind.
	monitoringAlert.WithLabelValues(s.Namespace, s.Name).Set(1)
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now()
	}
	if s.Spec.Suspended {
		return r.monitorStatus(ctx, s, monitoringObservation{reason: "MonitoringSuspended", message: "monitoring is suspended"})
	}
	thresholds := s.Spec.Monitoring
	if s.Spec.Interval.Duration < time.Minute || thresholds.MaxAgeSeconds < 60 || s.Spec.Interval.Duration > time.Duration(thresholds.MaxAgeSeconds)*time.Second {
		return r.monitorStatus(ctx, s, monitoringObservation{reason: "InvalidMonitoring", message: "interval must be between 60 seconds and maximum evidence age"})
	}
	var ep api.InferenceEndpoint
	if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.Template.Endpoint}, &ep); err != nil {
		return ctrl.Result{}, err
	}
	if !servesMonitoringRevision(&ep, s.Spec.Template) {
		return r.monitorStatus(ctx, s, monitoringObservation{reason: "RevisionNotServing", message: "monitoring must target a serving revision and digest"})
	}
	observation, pending, err := r.monitoringEvidence(ctx, s, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !pending && (s.Status.LastScheduledAt == nil || !now.Before(s.Status.LastScheduledAt.Add(s.Spec.Interval.Duration))) {
		if err := r.createMonitoringEvaluation(ctx, s, now); err != nil {
			return ctrl.Result{}, err
		}
	}
	return r.monitorStatus(ctx, s, observation)
}

func servesMonitoringRevision(ep *api.InferenceEndpoint, template api.EvaluationSpec) bool {
	for _, rev := range ep.Spec.Revisions {
		if rev.Name == template.Revision && rev.Digest == template.Digest && rev.Weight > 0 {
			return true
		}
	}
	return false
}

func (r *ScheduleReconciler) monitoringEvidence(ctx context.Context, s *api.EvaluationSchedule, now time.Time) (monitoringObservation, bool, error) {
	observation := monitoringObservation{reason: "MonitoringUnavailable", message: "no evaluation evidence"}
	if s.Status.LastEvaluation == "" {
		return observation, false, nil
	}
	var evaluation api.Evaluation
	if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Status.LastEvaluation}, &evaluation); err != nil && !apierrors.IsNotFound(err) {
		return observation, false, err
	}
	matching := reflect.DeepEqual(evaluation.Spec, s.Spec.Template)
	finished := evaluation.Status.Phase == phaseComplete || evaluation.Status.Phase == phaseFailed
	pending := matching && evaluation.Name != "" && !finished && s.Status.LastScheduledAt != nil && now.Sub(s.Status.LastScheduledAt.Time) < time.Hour
	if matching && finished {
		s.Status.LastMonitoringEvaluation = evaluation.Name
	}
	if s.Status.LastMonitoringEvaluation != "" {
		var evidence api.Evaluation
		if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Status.LastMonitoringEvaluation}, &evidence); err != nil && !apierrors.IsNotFound(err) {
			return observation, false, err
		}
		if reflect.DeepEqual(evidence.Spec, s.Spec.Template) {
			observation.healthy, observation.message = monitoringHealth(&evidence, s.Spec.Monitoring, now)
		}
	}
	observation.reason = "MonitoringBreach"
	if observation.healthy {
		observation.reason = "MonitoringHealthy"
	}
	return observation, pending, nil
}

func (r *ScheduleReconciler) createMonitoringEvaluation(ctx context.Context, s *api.EvaluationSchedule, now time.Time) error {
	slot := now.Unix() / int64(s.Spec.Interval.Seconds())
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%d", s.Namespace, s.Name, s.UID, s.Generation, slot)))
	name := fmt.Sprintf("monitor-%x", hash[:16])
	evaluation := &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{api.LabelAISystem: s.Spec.Template.AISystem}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: scheduleKind, Name: s.Name, UID: s.UID, Controller: new(true)}}}, Spec: s.Spec.Template}
	if err := r.Create(ctx, evaluation); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	s.Status.LastEvaluation = name
	s.Status.LastScheduledAt = new(metav1.NewTime(now))
	return nil
}

func (r *ScheduleReconciler) monitorStatus(ctx context.Context, s *api.EvaluationSchedule, observation monitoringObservation) (ctrl.Result, error) {
	status := metav1.ConditionFalse
	value := 1.0
	if observation.healthy {
		status = metav1.ConditionTrue
		value = 0
	}
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: "MonitoringHealthy", Status: status, Reason: observation.reason, Message: observation.message, ObservedGeneration: s.Generation})
	monitoringAlert.WithLabelValues(s.Namespace, s.Name).Set(value)
	return r.scheduleStatus(ctx, s, observation.healthy, observation.reason, observation.message)
}
