// Package contentkeys fences and destroys AISystem keys before deletion.
package contentkeys

import (
	"context"
	"slices"

	"github.com/tym83/cozyai/internal/controller/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const Finalizer = "ai.aenix.io/content-key"

var gvk = schema.GroupVersionKind{Group: "ai.aenix.io", Version: "v1alpha1", Kind: "AISystem"}

type Destroyer interface {
	Destroy(context.Context, string) error
}
type Reconciler struct {
	Client client.Client
	Keys   Destroyer
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := r.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if obj.GetDeletionTimestamp() == nil {
		if !slices.Contains(obj.GetFinalizers(), Finalizer) {
			base := obj.DeepCopy()
			obj.SetFinalizers(append(obj.GetFinalizers(), Finalizer))
			return ctrl.Result{}, r.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		}
		return ctrl.Result{}, nil
	}
	if !slices.Contains(obj.GetFinalizers(), Finalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.Keys.Destroy(ctx, string(obj.GetUID())); err != nil {
		return ctrl.Result{}, err
	}
	base := obj.DeepCopy()
	obj.SetFinalizers(slices.DeleteFunc(obj.GetFinalizers(), func(s string) bool { return s == Finalizer }))
	return ctrl.Result{}, r.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
func Setup(mgr ctrl.Manager, opts core.Options) error {
	if opts.ContentKeys == nil {
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return ctrl.NewControllerManagedBy(mgr).Named("content-keys").For(obj).Complete(&Reconciler{Client: mgr.GetClient(), Keys: opts.ContentKeys})
}
