package core

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// RecordConditions emits events only after a persisted condition transition.
func RecordConditions(recorder record.EventRecorder, obj runtime.Object, before, after []metav1.Condition) {
	if recorder == nil {
		return
	}
	for _, condition := range after {
		changed := true
		for _, old := range before {
			if old.Type == condition.Type && old.Status == condition.Status && old.Reason == condition.Reason && old.Message == condition.Message {
				changed = false
				break
			}
		}
		if !changed {
			continue
		}
		kind := corev1.EventTypeNormal
		if condition.Status == metav1.ConditionFalse {
			kind = corev1.EventTypeWarning
		}
		recorder.Eventf(obj, kind, condition.Reason, "%s=%s: %s", condition.Type, condition.Status, condition.Message)
	}
}
