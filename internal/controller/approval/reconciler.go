// Package approval validates digest-bound model approvals.
package approval

import (
	"context"
	"k8s.io/client-go/tools/record"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Reconciler struct {
	client.Client
	Recorder          record.EventRecorder
	ProviderNamespace string
}

func Setup(mgr ctrl.Manager, opts core.Options) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.ModelApproval{}).Complete(&Reconciler{Client: mgr.GetClient(), Recorder: mgr.GetEventRecorderFor("cozyai-approval"), ProviderNamespace: opts.ProviderNamespace})
}

// Matches evaluates current spec rather than a potentially stale Valid status.
func Matches(a *api.ModelApproval, ref api.ModelReference, digest string, trust bool, now time.Time) bool {
	kind := ref.Kind
	if kind == "" {
		kind = "Model"
	}
	approvedKind := a.Spec.Model.Kind
	if approvedKind == "" {
		approvedKind = "Model"
	}
	return a.DeletionTimestamp == nil && digest != "" && a.Spec.Digest == digest && a.Spec.Model.Name == ref.Name && approvedKind == kind && (!trust || a.Spec.TrustRemoteCode) && (a.Spec.ExpiresAt == nil || now.Before(a.Spec.ExpiresAt.Time))
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var a api.ModelApproval
	if err := r.Get(ctx, req.NamespacedName, &a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := a.DeepCopy()
	var digest string
	var err error
	if a.Spec.Model.Kind == "ClusterModel" {
		if a.Namespace == r.ProviderNamespace {
			var m api.ClusterModel
			err = r.Get(ctx, client.ObjectKey{Name: a.Spec.Model.Name}, &m)
			digest = m.Status.Digest
		}
	} else {
		var m api.Model
		err = r.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: a.Spec.Model.Name}, &m)
		digest = m.Status.Digest
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	a.Status.Valid = Matches(&a, a.Spec.Model, digest, false, time.Now())
	reason := "DigestMismatch"
	if a.Status.Valid {
		reason = "Valid"
	} else if a.Spec.ExpiresAt != nil && !time.Now().Before(a.Spec.ExpiresAt.Time) {
		reason = "Expired"
	}
	core.SetCondition(&a.Status.Conditions, a.Generation, api.ConditionReady, a.Status.Valid, reason, "")
	err = r.Status().Patch(ctx, &a, client.MergeFrom(before))
	if err == nil {
		core.RecordConditions(r.Recorder, &a, before.Status.Conditions, a.Status.Conditions)
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, err
}
