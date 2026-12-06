package parser

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// RequestGuard installs admission before the worker receives request privileges.
// Its client must be the controller's verified AppCluster client.
type RequestGuard struct {
	Client               client.Client
	Config               Config
	WorkerServiceAccount string
}

// Ensure returns true only after the API server has checked the current policy.
// The authenticated controller identity is obtained from the API server on every
// pass, including after kubeconfig rotation or impersonation changes.
func (g RequestGuard) Ensure(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if g.Client == nil {
		return false, errors.New("parser admission client is unavailable")
	}
	review := &authenticationv1.SelfSubjectReview{}
	if err := g.Client.Create(ctx, review); err != nil {
		return false, fmt.Errorf("parser admission: discover controller identity: %w", err)
	}
	desired, binding, err := RequestAdmission(g.Config, g.WorkerServiceAccount, review.Status.UserInfo.Username)
	if err != nil {
		return false, err
	}
	var live admissionv1.ValidatingAdmissionPolicy
	err = g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := g.Client.Create(ctx, desired); err != nil {
			return false, fmt.Errorf("parser admission: create policy: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("parser admission: read policy: %w", err)
	}
	if !g.owns(&live) {
		return false, errors.New("parser admission policy ownership conflict")
	}
	if !reflect.DeepEqual(live.Spec, desired.Spec) {
		live.Spec = desired.Spec
		if err := g.Client.Update(ctx, &live); err != nil {
			return false, fmt.Errorf("parser admission: update policy: %w", err)
		}
		return false, nil
	}
	if live.Generation == 0 || live.Status.ObservedGeneration != live.Generation || live.Status.TypeChecking == nil || len(live.Status.TypeChecking.ExpressionWarnings) != 0 {
		return false, nil
	}
	ready, err := g.ensureBinding(ctx, binding)
	if err != nil || !ready {
		return false, err
	}
	return g.probe(ctx, desired.Name)
}

func (g RequestGuard) owns(object client.Object) bool {
	labels := object.GetLabels()
	return object.GetDeletionTimestamp().IsZero() && labels[api.LabelManaged] == labelTrue && labels[api.LabelTenant] == g.Config.Tenant && labels[KnowledgeUIDLabel] == g.Config.KnowledgeUID
}

func (g RequestGuard) ensureBinding(ctx context.Context, desired *admissionv1.ValidatingAdmissionPolicyBinding) (bool, error) {
	var live admissionv1.ValidatingAdmissionPolicyBinding
	err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := g.Client.Create(ctx, desired); err != nil {
			return false, fmt.Errorf("parser admission: create binding: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("parser admission: read binding: %w", err)
	}
	if !g.owns(&live) {
		return false, errors.New("parser admission binding ownership conflict")
	}
	if !reflect.DeepEqual(live.Spec, desired.Spec) {
		live.Spec = desired.Spec
		if err := g.Client.Update(ctx, &live); err != nil {
			return false, fmt.Errorf("parser admission: update binding: %w", err)
		}
		return false, nil
	}
	return true, nil
}

// A persisted binding has no activation status. A dry-run controller CREATE must
// reach this exact policy and be denied before any worker can receive authority.
func (g RequestGuard) probe(ctx context.Context, policyName string) (bool, error) {
	c := g.Config
	c.Attempt = "00000000-0000-4000-8000-000000000000"
	c.Format = "md"
	c.InputSHA256 = strings.Repeat("0", 64)
	request, err := AccessRequest(c, 0)
	if err != nil {
		return false, err
	}
	err = g.Client.Create(ctx, request, client.DryRunAll)
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'") && strings.Contains(err.Error(), "parser request mutation is not authorized") {
		return true, nil
	}
	if err == nil || apierrors.IsAlreadyExists(err) {
		return false, nil
	}
	return false, fmt.Errorf("parser admission: verify activation: %w", err)
}

// Remove retires the admission objects after worker credentials are revoked and
// all reservations are gone. It never adopts or deletes another owner's policy.
func (g RequestGuard) Remove(ctx context.Context) (bool, error) {
	if g.Client == nil {
		return false, errors.New("parser admission client is unavailable")
	}
	for _, name := range AccessRequestNames(g.Config.KnowledgeUID) {
		var request coordinationv1.Lease
		err := g.Client.Get(ctx, client.ObjectKey{Namespace: g.Config.Tenant, Name: name}, &request)
		if err == nil {
			return false, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("parser admission: inspect remaining requests: %w", err)
		}
	}
	name := requestAdmissionName(g.Config.KnowledgeUID)
	for _, object := range []client.Object{&admissionv1.ValidatingAdmissionPolicyBinding{}, &admissionv1.ValidatingAdmissionPolicy{}} {
		err := g.Client.Get(ctx, client.ObjectKey{Name: name}, object)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("parser admission: inspect cleanup: %w", err)
		}
		if !g.owns(object) {
			return false, errors.New("parser admission cleanup ownership conflict")
		}
		uid, version := object.GetUID(), object.GetResourceVersion()
		if err := g.Client.Delete(ctx, object, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("parser admission: remove: %w", err)
		}
		return false, nil
	}
	return true, nil
}
