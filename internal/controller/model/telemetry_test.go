package model

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/tym83/cozyai/internal/controller/core"
)

func TestAcquisitionTelemetrySecret(t *testing.T) {
	job := &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "download"}}}}}}
	ConfigureJob(job, core.Options{ModelBucket: "models", ModelBucketSecret: "bucket", WorkloadTelemetrySecret: "otel"})
	c := job.Spec.Template.Spec.Containers[0]
	if len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != "otel" {
		t.Fatal("acquisition missing OTEL Secret")
	}
	envByName := make(map[string]corev1.EnvVar, len(c.Env))
	for _, env := range c.Env {
		envByName[env.Name] = env
	}
	if envByName["MODEL_BUCKET"].Value != "models" {
		t.Fatal("destination bucket changed")
	}
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		env, ok := envByName["MODEL_BUCKET_"+key]
		if !ok || env.Value != "" || env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
			t.Fatalf("%s must remain a Secret projection", key)
		}
		ref := env.ValueFrom.SecretKeyRef
		if ref.Name != "bucket" || ref.Key != key {
			t.Fatalf("%s projects an unexpected credential Secret", key)
		}
	}
}
