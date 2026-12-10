package model

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/approval"
)

// pendingCodeDigest accepts only a policy-checked result from this Job's pod.
// It grants no serving permission and does not mark any pipeline stage complete.
func pendingCodeDigest(ctx context.Context, c client.Client, job *batchv1.Job) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		owned := false
		for _, owner := range pod.OwnerReferences {
			if owner.UID == job.UID && owner.Kind == "Job" && owner.Controller != nil && *owner.Controller {
				owned = true
			}
		}
		if !owned {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			t := container.State.Terminated
			if container.Name != downloadContainerName || t == nil || t.ExitCode == 0 || len(t.Message) > 4096 {
				continue
			}
			var result struct {
				ApprovalRequired bool   `json:"approvalRequired"`
				Digest           string `json:"digest"`
			}
			decoder := json.NewDecoder(strings.NewReader(t.Message))
			decoder.DisallowUnknownFields()
			var trailing any
			if decoder.Decode(&result) == nil && decoder.Decode(&trailing) == io.EOF && result.ApprovalRequired && modelDigest.MatchString(result.Digest) {
				return result.Digest, nil
			}
		}
	}
	return "", nil
}

func (r *Reconciler) approvedCodeDigest(ctx context.Context, tenant, name, digest string) (string, error) {
	if r.ClusterScoped || !modelDigest.MatchString(digest) {
		return "", nil
	}
	var approvals api.ModelApprovalList
	if err := r.List(ctx, &approvals, client.InNamespace(tenant)); err != nil {
		return "", err
	}
	for _, a := range approvals.Items {
		if approval.Matches(&a, api.ModelReference{Kind: "Model", Name: name}, digest, true, time.Now()) {
			return digest, nil
		}
	}
	return "", nil
}
