package inference

import (
	"context"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/approval"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"time"
)

// ResolveArtifact rechecks current approval spec, including expiry and deletion,
// instead of trusting the catalog's asynchronously updated Approved condition.
func ResolveArtifact(ctx context.Context, c client.Reader, tenant, provider string, ref api.ModelReference, pinned string) (Artifact, error) {
	var spec api.ModelSpec
	var status api.ModelStatus
	approvalNamespace := tenant
	if ref.Kind == "ClusterModel" {
		var m api.ClusterModel
		if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, &m); err != nil {
			return Artifact{}, err
		}
		spec, status = m.Spec, m.Status
		approvalNamespace = provider
	} else {
		var m api.Model
		if err := c.Get(ctx, client.ObjectKey{Namespace: tenant, Name: ref.Name}, &m); err != nil {
			return Artifact{}, err
		}
		spec, status = m.Spec, m.Status
	}
	if status.Phase != api.ModelReady || status.Scan == nil || status.Scan.Result != "Passed" {
		return Artifact{}, fmt.Errorf("model has not passed acquisition and scan")
	}
	if pinned != "" && pinned != status.Digest {
		return Artifact{}, fmt.Errorf("pinned revision digest does not match model")
	}
	trust := spec.TrustRemoteCode || status.Scan.HasExecutableCode
	if tenant == provider && (ref.Kind != "ClusterModel" || trust || (spec.Format != "safetensors" && spec.Format != "")) {
		return Artifact{}, fmt.Errorf("provider endpoints require safe ClusterModel artifacts")
	}
	var approvals api.ModelApprovalList
	if err := c.List(ctx, &approvals, client.InNamespace(approvalNamespace)); err != nil {
		return Artifact{}, err
	}
	for _, a := range approvals.Items {
		if approval.Matches(&a, ref, status.Digest, trust, time.Now()) {
			format := spec.Format
			if format == "" {
				format = "safetensors"
			}
			return Artifact{Digest: status.Digest, Format: format, TrustRemoteCode: trust, Type: spec.Type, BaseModel: spec.BaseModel}, nil
		}
	}
	return Artifact{}, fmt.Errorf("model digest has no current approval")
}

func ValidateAdapter(adapter Artifact, revisions []api.EndpointRevision) error {
	if adapter.Type != api.ModelTypeLoRAAdapter || adapter.BaseModel == nil {
		return fmt.Errorf("LoRA reference must identify an adapter with a base model")
	}
	if adapter.Format != "safetensors" {
		return fmt.Errorf("LoRA adapters require safetensors")
	}
	kind := func(ref api.ModelReference) string {
		if ref.Kind == "" {
			return "Model"
		}
		return ref.Kind
	}
	for _, revision := range revisions {
		if adapter.BaseModel.Name != revision.Model.Name || kind(*adapter.BaseModel) != kind(revision.Model) {
			return fmt.Errorf("adapter base model does not match revision %s", revision.Name)
		}
	}
	return nil
}
