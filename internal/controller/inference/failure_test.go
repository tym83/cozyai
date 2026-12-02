package inference

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"testing"
)

func TestPodFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status corev1.PodStatus
		want   api.EndpointFailureReason
	}{
		{"healthy", corev1.PodStatus{}, ""},
		{"image", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}, api.ReasonImagePull},
		{"verification", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}}, api.ReasonModelLoad},
		{"capacity", corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}}}, api.ReasonNoCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := PodFailure([]corev1.Pod{{Status: tc.status}})
			if got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}
