package guardrails

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
)

// ContentFinalizer prevents deletion before content keys are fenced and destroyed.
const ContentFinalizer = "ai.aenix.io/content-key"

// SystemGVK identifies the authoritative content logging policy object.
var SystemGVK = schema.GroupVersionKind{Group: "ai.aenix.io", Version: "v1alpha1", Kind: "AISystem"}

// ContentRecorder reads logging policy from the authoritative AISystem on every
// request. A missing, deleting or unprotected system cannot create a new key.
type ContentRecorder struct {
	Client client.Client
	Store  interface {
		Write(context.Context, contentlog.System, string, string, []byte) error
	}
}

// Record applies the current system logging and retention policy.
func (r ContentRecorder) Record(ctx context.Context, req Request, p ai.AIGuardrails, action string) error {
	organization, err := (KubernetesPolicies{Reader: r.Client}).OrganizationPolicy(ctx, req.Tenant)
	if err != nil {
		return err
	}
	return r.RecordSnapshot(ctx, req, p, organization, action)
}

// RecordSnapshot logs using the organization generation resolved for this request.
func (r ContentRecorder) RecordSnapshot(ctx context.Context, req Request, p ai.AIGuardrails, organization *ai.AIOrganizationPolicy, action string) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(SystemGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: req.Tenant, Name: p.Spec.AISystem}, obj); err != nil {
		return err
	}
	if obj.GetDeletionTimestamp() != nil {
		return errors.New("system deleting")
	}
	if !slices.Contains(obj.GetFinalizers(), ContentFinalizer) {
		return errors.New("content key lifecycle not ready")
	}
	mode, _, err := unstructured.NestedString(obj.Object, "spec", "contentLogging")
	if err != nil {
		return err
	}
	if organization != nil {
		mode = organization.Spec.ContentLogging
	}
	days := int64(183)
	if value := obj.GetAnnotations()["ai.aenix.io/content-retention-days"]; value != "" {
		days, err = strconv.ParseInt(value, 10, 32)
		if err != nil {
			return errors.New("invalid content retention")
		}
	}
	if days < 1 || days > 3660 {
		return errors.New("content retention out of range")
	}
	risk, _, _ := unstructured.NestedString(obj.Object, "spec", "riskClass")
	if risk == "high" && mode != "off" && days < 183 {
		return errors.New("high risk retention below 183 days")
	}
	if mode == "" {
		mode = "hashed"
	}
	err = r.Store.Write(ctx, contentlog.System{UID: string(obj.GetUID()), Tenant: req.Tenant, Name: obj.GetName(), Mode: mode, Retention: time.Duration(days) * 24 * time.Hour}, req.Phase, action, req.Body)
	if err != nil {
		return fmt.Errorf("record content policy: %w", err)
	}
	return nil
}
