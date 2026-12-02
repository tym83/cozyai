package model

import (
	"context"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ProjectSourceSecrets copies only source-specific keys from the owning tenant.
// Kubeconfig and unrelated secret data can never be selected through a source.
func ProjectSourceSecrets(ctx context.Context, management client.Reader, destination client.Client, namespace string, spec api.ModelSpec) error {
	required := map[string][]string{}
	if hf := spec.Source.HuggingFace; hf != nil && hf.TokenSecretRef != nil {
		required[hf.TokenSecretRef.Name] = []string{hf.TokenSecretRef.Key}
	}
	if s3 := spec.Source.S3; s3 != nil && s3.CredentialsSecretName != "" {
		required[s3.CredentialsSecretName] = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}
	}
	if oci := spec.Source.OCI; oci != nil && oci.PullSecretName != "" {
		required[oci.PullSecretName] = []string{corev1.DockerConfigJsonKey}
	}
	for name, keys := range required {
		var source corev1.Secret
		if err := management.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &source); err != nil {
			return err
		}
		// A workload kubeconfig is never an allowed model credential source.
		if _, ok := source.Data["super-admin.svc"]; ok {
			return fmt.Errorf("workload kubeconfig cannot be used as model credentials")
		}
		projected := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: core.Labels(namespace, "", nil)}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{}}
		for _, key := range keys {
			value, ok := source.Data[key]
			if !ok || len(value) == 0 {
				return fmt.Errorf("model credential Secret %s is missing required key", name)
			}
			projected.Data[key] = value
		}
		if len(keys) == 1 && keys[0] == corev1.DockerConfigJsonKey {
			projected.Type = corev1.SecretTypeDockerConfigJson
		}
		if err := core.Apply(ctx, destination, projected); err != nil {
			return err
		}
	}
	return nil
}
