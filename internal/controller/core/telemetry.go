package core

import corev1 "k8s.io/api/core/v1"

// ConfigureTelemetry references a workload-local Secret. Credentials never cross
// cluster boundaries through the management API; provisioning belongs to GitOps.
func ConfigureTelemetry(container *corev1.Container, secret string) {
	if secret == "" {
		return
	}
	container.EnvFrom = append(container.EnvFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secret}}})
}
