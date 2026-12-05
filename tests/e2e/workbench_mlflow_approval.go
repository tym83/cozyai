package e2e

import (
	"context"
	"errors"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func verifyMLflowApprovals(ctx context.Context, reader client.Reader, f mlflowFixture, model *api.Model, now time.Time) error {
	matching, err := listMLflowApprovals(ctx, reader, model)
	if err != nil {
		return err
	}
	if f.Phase == "draft" {
		if len(matching) != 0 || model.Status.ApprovedBy != "" {
			return errors.New("draft fixture already has approval authority")
		}
		return nil
	}
	if len(matching) != 1 {
		return errors.New("approved fixture requires exactly one model approval")
	}
	a := matching[0]
	if a.UID == "" || !a.DeletionTimestamp.IsZero() || a.Spec.Digest != model.Status.Digest || a.Spec.TrustRemoteCode || a.Spec.ApprovedBy == "" || a.Spec.ApprovedBy == f.Requester || strings.HasPrefix(a.Spec.ApprovedBy, "policy/") || a.Spec.ChangeRequest == "" || !a.Status.Valid || model.Status.ApprovedBy != a.Name || (a.Spec.ExpiresAt != nil && !now.Before(a.Spec.ExpiresAt.Time)) {
		return errors.New("fixture approval is stale, unsafe or lacks separation of duties")
	}
	change := &unstructured.Unstructured{}
	change.SetAPIVersion("aep.aenix.io/v1alpha1")
	change.SetKind("ChangeRequest")
	if err := reader.Get(ctx, client.ObjectKey{Namespace: "tenant-" + f.Organization, Name: a.Spec.ChangeRequest}, change); err != nil {
		return errors.New("fixture AEP approval receipt unavailable")
	}
	return verifyMLflowChange(f, model, &a, change, now)
}

func verifyMLflowChange(f mlflowFixture, model *api.Model, a *api.ModelApproval, change *unstructured.Unstructured, now time.Time) error {
	get := func(path ...string) string {
		value, _, _ := unstructured.NestedString(change.Object, path...)
		return value
	}
	if change.GetUID() == "" || !change.GetDeletionTimestamp().IsZero() || get("spec", "organization") != f.Organization || get("spec", "operation") != "model-approve" || get("spec", "requester") != f.Requester || get("spec", "target", "kind") != "AI" || get("spec", "target", "name") != model.Name || get("spec", "target", "environment") != f.Tier || get("spec", "desired", "digest") != model.Status.Digest || get("status", "phase") != "Applied" {
		return errors.New("fixture AEP receipt does not match the applied model approval")
	}
	trust, found, err := unstructured.NestedBool(change.Object, "spec", "desired", "trustRemoteCode")
	if err != nil || !found || trust {
		return errors.New("fixture AEP receipt permits executable model code")
	}
	approvals, _, err := unstructured.NestedSlice(change.Object, "status", "approvals")
	if err != nil {
		return errors.New("invalid fixture AEP approvers")
	}
	for _, record := range approvals {
		fields, ok := record.(map[string]any)
		if !ok {
			continue
		}
		user, _ := fields["user"].(string)
		timestamp, _ := fields["time"].(string)
		at, err := time.Parse(time.RFC3339Nano, timestamp)
		if err == nil && user == a.Spec.ApprovedBy && user != f.Requester && !at.After(now) && !at.Before(change.GetCreationTimestamp().Time) && !at.After(a.CreationTimestamp.Time) {
			return nil
		}
	}
	return errors.New("fixture AEP receipt has no matching independent human approval")
}

func listMLflowApprovals(ctx context.Context, reader client.Reader, model *api.Model) ([]api.ModelApproval, error) {
	var matching []api.ModelApproval
	continuation := ""
	for page := 0; ; page++ {
		var list api.ModelApprovalList
		if page >= 10 {
			return nil, errors.New("fixture approval inventory exceeds 1000 rows")
		}
		if err := reader.List(ctx, &list, client.InNamespace(model.Namespace), client.Limit(100), client.Continue(continuation)); err != nil {
			return nil, errors.New("fixture approval inventory unavailable")
		}
		for _, a := range list.Items {
			if a.Spec.Model.Name == model.Name && (a.Spec.Model.Kind == "" || a.Spec.Model.Kind == "Model") {
				matching = append(matching, a)
			}
		}
		next := list.GetContinue()
		if next == "" {
			break
		}
		if next == continuation {
			return nil, errors.New("fixture approval pagination did not advance")
		}
		continuation = next
	}
	return matching, nil
}
