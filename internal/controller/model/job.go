// Package model reconciles model acquisition in isolated workload clusters.
package model

import (
	"encoding/json"
	"fmt"
	"regexp"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
)

const downloadContainerName = "download"

var pinnedImage = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// RenderJob supplies the immutable source as JSON, never as shell code. The
// downloader reports a compact ModelStatus in its termination message; it has
// no Kubernetes token and cannot patch model status itself.
func RenderJob(name, namespace, tenant, image string, spec api.ModelSpec) (*batchv1.Job, error) {
	if !pinnedImage.MatchString(image) {
		return nil, fmt.Errorf("downloader image must be pinned by digest")
	}
	source, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	labels := core.Labels(tenant, "", map[string]string{"ai.aenix.io/model-job": name})
	container := corev1.Container{
		Name: downloadContainerName, Image: image, Args: []string{"acquire"}, Env: []corev1.EnvVar{{Name: "MODEL_SPEC", Value: string(source)}},
		VolumeMounts:    []corev1.VolumeMount{{Name: "work", MountPath: "/work"}},
		Resources:       corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: core.Ptr(false), ReadOnlyRootFilesystem: core.Ptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
	}
	if hf := spec.Source.HuggingFace; hf != nil && hf.TokenSecretRef != nil {
		container.Env = append(container.Env, corev1.EnvVar{Name: "HF_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: hf.TokenSecretRef.Name}, Key: hf.TokenSecretRef.Key}}})
	}
	if s3 := spec.Source.S3; s3 != nil && s3.CredentialsSecretName != "" {
		container.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: s3.CredentialsSecretName}}}}
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels}, Spec: batchv1.JobSpec{BackoffLimit: core.Ptr[int32](0), ActiveDeadlineSeconds: core.Ptr[int64](3600), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
		AutomountServiceAccountToken: core.Ptr(false), RestartPolicy: corev1.RestartPolicyNever,
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: core.Ptr(true), RunAsUser: core.Ptr[int64](65532), FSGroup: core.Ptr[int64](65532), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers:      []corev1.Container{container}, Volumes: []corev1.Volume{{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
	}}}}
	if oci := spec.Source.OCI; oci != nil && oci.PullSecretName != "" {
		job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, corev1.Volume{Name: "registry", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: oci.PullSecretName, Items: []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}}}}})
		job.Spec.Template.Spec.Containers[0].VolumeMounts = append(job.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "registry", MountPath: "/registry", ReadOnly: true})
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "DOCKER_CONFIG", Value: "/registry"})
	}
	return job, nil
}

// ConfigureJob injects destination configuration; credential values remain in Secrets.
func ConfigureJob(job *batchv1.Job, opts core.Options) {
	c := &job.Spec.Template.Spec.Containers[0]
	core.ConfigureTelemetry(c, opts.WorkloadTelemetrySecret)
	c.Env = append(c.Env, corev1.EnvVar{Name: "MODEL_BUCKET", Value: opts.ModelBucket}, corev1.EnvVar{Name: "MODEL_BUCKET_ENDPOINT", Value: opts.ModelBucketEndpoint})
	if opts.HFEndpoint != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "HF_ENDPOINT", Value: opts.HFEndpoint})
	}
	if opts.ModelBucketSecret != "" {
		for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
			c.Env = append(c.Env, corev1.EnvVar{Name: "MODEL_BUCKET_" + key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: opts.ModelBucketSecret}, Key: key}}})
		}
	}
}
