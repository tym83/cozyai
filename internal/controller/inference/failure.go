package inference

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// PodFailure preserves stable gateway-facing reasons without parsing localized
// scheduler messages. Quota admission failures are handled at apply time.
func PodFailure(pods []corev1.Pod) (api.EndpointFailureReason, string) {
	for _, pod := range pods {
		statuses := append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, s := range statuses {
			if s.State.Waiting != nil {
				switch s.State.Waiting.Reason {
				case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
					return api.ReasonImagePull, s.State.Waiting.Message
				case "CrashLoopBackOff":
					return api.ReasonModelLoad, s.State.Waiting.Message
				}
			}
			if s.State.Terminated != nil && s.State.Terminated.ExitCode != 0 {
				return api.ReasonModelLoad, s.State.Terminated.Message
			}
		}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == "Unschedulable" {
				return api.ReasonNoCapacity, c.Message
			}
		}
	}
	return "", ""
}
