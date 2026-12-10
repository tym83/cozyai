package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/approval"
	"github.com/tym83/cozyai/internal/controller/core"
)

var modelDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// DecodeResult validates the downloader protocol without accepting status fields
// such as ApprovedBy or conditions from a workload-cluster process.
func DecodeResult(message, bucket string, spec api.ModelSpec) (api.ModelStatus, error) {
	var result struct {
		Digest      string         `json:"digest"`
		StorageURI  string         `json:"storageURI"`
		ManifestURI string         `json:"manifestURI"`
		AIBOMURI    string         `json:"aibomURI"`
		SignedBy    string         `json:"signedBy"`
		SizeBytes   int64          `json:"sizeBytes"`
		Scan        *api.ModelScan `json:"scan"`
	}
	if len(message) > 4096 || bucket == "" {
		return api.ModelStatus{}, fmt.Errorf("invalid downloader result or bucket")
	}
	decoder := json.NewDecoder(bytes.NewBufferString(message))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return api.ModelStatus{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return api.ModelStatus{}, fmt.Errorf("trailing result data")
	}
	if !modelDigest.MatchString(result.Digest) || result.SizeBytes < 1 {
		return api.ModelStatus{}, fmt.Errorf("invalid model digest or size")
	}
	prefix := "s3://" + bucket + "/models/sha256/" + result.Digest[7:] + "/"
	if result.StorageURI != prefix+"weights/" || result.ManifestURI != prefix+"manifest.json" || result.AIBOMURI != prefix+"bom.json" {
		return api.ModelStatus{}, fmt.Errorf("result does not reference configured content-addressed bucket")
	}
	if result.Scan == nil || result.Scan.Result != "Passed" || result.Scan.Scanner == "" {
		return api.ModelStatus{}, fmt.Errorf("missing successful scan")
	}
	if spec.Signing != nil && (spec.Signing.Required || spec.Signing.Identity != "") && (result.SignedBy == "" || result.SignedBy != spec.Signing.Identity) {
		return api.ModelStatus{}, fmt.Errorf("required signature identity was not verified")
	}
	return api.ModelStatus{Digest: result.Digest, StorageURI: result.StorageURI, ManifestURI: result.ManifestURI, AIBOMURI: result.AIBOMURI, SignedBy: result.SignedBy, SizeBytes: result.SizeBytes, Scan: result.Scan}, nil
}

func (r *Reconciler) applyResult(ctx context.Context, c client.Client, job *batchv1.Job, obj client.Object, spec api.ModelSpec, status *api.ModelStatus, tenant string) error {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return err
	}
	for _, pod := range pods.Items {
		owned := false
		for _, owner := range pod.OwnerReferences {
			if owner.UID == job.UID && owner.Kind == "Job" && owner.Controller != nil && *owner.Controller {
				owned = true
			}
		}
		if !owned || pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			if container.Name != downloadContainerName || container.State.Terminated == nil || container.State.Terminated.ExitCode != 0 {
				continue
			}
			result, err := DecodeResult(container.State.Terminated.Message, r.Options.ModelBucket, spec)
			if err != nil {
				return err
			}
			return r.approveResult(ctx, obj, spec, status, tenant, result)
		}
	}
	return fmt.Errorf("successful Job has no owned successful downloader result")
}

// approveResult re-evaluates approval over the durable, verified acquisition
// result. Completed Job pods may be garbage-collected without losing the model.
func (r *Reconciler) approveResult(ctx context.Context, obj client.Object, spec api.ModelSpec, status *api.ModelStatus, tenant string, result api.ModelStatus) error {
	result.Conditions = status.Conditions
	result.ObservedGeneration = obj.GetGeneration()
	result.Phase = api.ModelScanning
	result.ApprovedBy = ""
	for _, typ := range []string{api.ConditionDownloaded, api.ConditionScanned, "Verified"} {
		core.SetCondition(&result.Conditions, obj.GetGeneration(), typ, true, "PipelinePassed", "")
	}
	core.SetCondition(&result.Conditions, obj.GetGeneration(), api.ConditionSignatureVerified, result.SignedBy != "", "SignatureChecked", "")
	ref := api.ModelReference{Kind: "Model", Name: obj.GetName()}
	if r.ClusterScoped {
		ref.Kind = "ClusterModel"
	}
	var approvals api.ModelApprovalList
	if err := r.List(ctx, &approvals, client.InNamespace(tenant)); err != nil {
		return err
	}
	trust := spec.TrustRemoteCode || result.Scan.HasExecutableCode
	for _, a := range approvals.Items {
		if approval.Matches(&a, ref, result.Digest, trust, time.Now()) {
			result.ApprovedBy = a.Name
			break
		}
	}
	if result.ApprovedBy == "" && r.Options.AutoApproveModels && !r.ClusterScoped && !trust {
		a := &api.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "auto-" + string(obj.GetUID()), Namespace: tenant}, Spec: api.ModelApprovalSpec{Model: ref, Digest: result.Digest, ApprovedBy: "policy/tenant-safe-models", Reason: "Scanned tenant-owned model without executable code"}}
		if err := r.Create(ctx, a); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		// Re-read on the next reconciliation; an existing name never grants approval.
	}
	approved := result.ApprovedBy != ""
	if approved {
		result.Phase = api.ModelReady
	}
	message := ""
	if !approved {
		// Scan and verification passed; only a current approval is missing. Say so,
		// otherwise an expired approval looks like a scan that never finished.
		message = "no current ModelApproval for digest " + result.Digest + " (missing, expired or trustRemoteCode mismatch)"
	}
	core.SetCondition(&result.Conditions, obj.GetGeneration(), api.ConditionApproved, approved, "ApprovalEvaluated", message)
	core.SetCondition(&result.Conditions, obj.GetGeneration(), api.ConditionReady, approved, "ApprovalEvaluated", message)
	*status = result
	return nil
}

func storedResult(status api.ModelStatus, bucket string, spec api.ModelSpec) (api.ModelStatus, error) {
	data, err := json.Marshal(map[string]any{"digest": status.Digest, "storageURI": status.StorageURI, "manifestURI": status.ManifestURI, "aibomURI": status.AIBOMURI, "signedBy": status.SignedBy, "sizeBytes": status.SizeBytes, "scan": status.Scan})
	if err != nil {
		return api.ModelStatus{}, err
	}
	return DecodeResult(string(data), bucket, spec)
}
