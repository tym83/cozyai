package model

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/tym83/cozyai/internal/controller/core"
)

func TestOptionalHuggingFaceEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "https://mirror.example"} {
		job := &batchv1.Job{}
		job.Spec.Template.Spec.Containers = []corev1.Container{{Name: "download"}}
		ConfigureJob(job, core.Options{HFEndpoint: endpoint})
		found := false
		for _, env := range job.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "HF_ENDPOINT" {
				found = true
				if env.Value == "" || env.Value != endpoint {
					t.Fatal("invalid endpoint override")
				}
			}
		}
		if found != (endpoint != "") {
			t.Fatal("empty endpoint must use the downloader default")
		}
	}
}
