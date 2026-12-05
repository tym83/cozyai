package inference

import (
	"context"
	"encoding/json"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// configureNIM retains the digest-verified catalog mount, common network policy,
// gateway relay, approval checks and metering. NIM cannot fetch alternate weights.
func configureNIM(e *api.InferenceEndpoint, d *appsv1.Deployment) {
	c := &d.Spec.Template.Spec.Containers[0]
	c.Command = nil // use the NVIDIA image entrypoint
	c.Args = nil
	served := e.Namespace + "/" + e.Name
	if e.Spec.Publish != nil {
		served = e.Spec.Publish.Name
	}
	c.Env = append(c.Env,
		corev1.EnvVar{Name: "NIM_MODEL_PATH", Value: "/models/base"},
		corev1.EnvVar{Name: "NIM_MODEL_PROFILE", Value: e.Spec.NIM.Profile},
		corev1.EnvVar{Name: "NIM_SERVED_MODEL_NAME", Value: served},
		corev1.EnvVar{Name: "NIM_SERVER_PORT", Value: "8000"},
		corev1.EnvVar{Name: "NIM_DISABLE_MODEL_DOWNLOAD", Value: "true"},
		corev1.EnvVar{Name: "NIM_TRUST_CUSTOM_CODE", Value: "false"},
		corev1.EnvVar{Name: "NIM_CACHE_PATH", Value: "/tmp/nim-cache"},
		corev1.EnvVar{Name: "NIM_WRITABLE_ROOT", Value: "/tmp/nim"},
		corev1.EnvVar{Name: "NGC_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: e.Spec.NIM.NGCSecretRef.Name}, Key: e.Spec.NIM.NGCSecretRef.Key}}},
	)
	d.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: e.Spec.NIM.ImagePullSecret}}
}

func validateNIMSecrets(ctx context.Context, c client.Reader, ns string, opts *api.NIMOptions) error {
	var token, pull corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: opts.NGCSecretRef.Name}, &token); err != nil || len(token.Data[opts.NGCSecretRef.Key]) == 0 {
		return fmt.Errorf("NIM NGC Secret or key unavailable in workload namespace")
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: opts.ImagePullSecret}, &pull); err != nil || pull.Type != corev1.SecretTypeDockerConfigJson || !json.Valid(pull.Data[corev1.DockerConfigJsonKey]) {
		return fmt.Errorf("NIM image pull Secret unavailable or invalid in workload namespace")
	}
	return nil
}
