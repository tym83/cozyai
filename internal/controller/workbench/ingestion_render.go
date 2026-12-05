package workbench

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func renderIngestionMigration(k *api.AIKnowledgeBase, c KnowledgeRuntime) (*corev1.ConfigMap, *batchv1.Job, error) {
	config, err := ingestionConfig(k, c)
	if err != nil {
		return nil, nil, err
	}
	databaseSecret := ""
	for _, binding := range c.Ingestion {
		if binding.KnowledgeName == k.Name && binding.KnowledgeUID == string(k.UID) {
			databaseSecret = binding.DatabaseSecret
		}
	}
	data, _ := json.Marshal(config)
	// Content-addressed projection prevents an old immutable Job from reading a
	// newer configuration. Only references, never Secret bytes, enter the digest.
	version, _ := json.Marshal([]string{string(data), databaseSecret, c.TrustBundleSecret, c.Image})
	digest := sha256.Sum256(version)
	name := knowledgeName(k) + "-ingest-" + hex.EncodeToString(digest[:8])
	cm := &corev1.ConfigMap{ObjectMeta: metadata(k, name), Immutable: new(true), Data: map[string]string{"ingestion.json": string(data)}}
	projection := func(secret, key string) corev1.VolumeProjection {
		return corev1.VolumeProjection{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Items: []corev1.KeyToPath{{Key: key, Path: key}}}}
	}
	job := &batchv1.Job{ObjectMeta: metadata(k, name), Spec: batchv1.JobSpec{BackoffLimit: new(int32(3)), ActiveDeadlineSeconds: new(int64(300)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: knowledgeLabels(k)}, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: new(false),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), RunAsUser: new(int64(65532)), RunAsGroup: new(int64(65532)), FSGroup: new(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Volumes: []corev1.Volume{
			{Name: configName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}},
			{Name: credentialsVolume, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{DefaultMode: new(int32(0o440)), Sources: []corev1.VolumeProjection{projection(databaseSecret, "database-dsn"), projection(c.TrustBundleSecret, "ca.crt")}}}},
		},
		Containers: []corev1.Container{{
			Name: "migrate", Image: c.Image, Command: []string{ingestionBinary}, Args: []string{"--migrate"}, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{allCapabilities}}},
			VolumeMounts: []corev1.VolumeMount{{Name: configName, MountPath: workbenchConfigPath, ReadOnly: true}, {Name: credentialsVolume, MountPath: "/etc/workbench/ingestion-credentials", ReadOnly: true}},
			Resources:    corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")}},
		}},
	}}}}
	return cm, job, nil
}
