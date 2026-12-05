package core

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestTelemetrySecretIsExplicitAndPreservesCredentials(t *testing.T) {
	c := corev1.Container{Env: []corev1.EnvVar{{Name: "MODEL_BUCKET", Value: "models"}}, EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "source"}}}}}
	ConfigureTelemetry(&c, "")
	if len(c.EnvFrom) != 1 {
		t.Fatal("disabled telemetry changed container")
	}
	ConfigureTelemetry(&c, "cozyai-telemetry")
	if len(c.EnvFrom) != 2 || c.EnvFrom[0].SecretRef.Name != "source" || c.EnvFrom[1].SecretRef.Name != "cozyai-telemetry" || c.EnvFrom[1].SecretRef.Optional != nil || len(c.Env) != 1 {
		t.Fatal("invalid Secret projection")
	}
}
