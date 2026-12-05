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
	if len(c.Env) != 5 {
		t.Fatal("destination credential projection changed")
	}
}
