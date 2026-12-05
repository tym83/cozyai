// Package contentkeys fences and destroys AISystem keys before deletion.
package contentkeys

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/controller/core"
)

// Finalizer retains the system until its content key is destroyed.
const Finalizer = "ai.aenix.io/content-key"

var gvk = schema.GroupVersionKind{Group: "ai.aenix.io", Version: "v1alpha1", Kind: "AISystem"}

// Destroyer fences writes and destroys a system content key.
type Destroyer interface {
	Destroy(context.Context, string) error
}

// Reconciler protects the lifecycle of per-system content keys.
type Reconciler struct {
	Client client.Client
	Keys   Destroyer
}

// Reconcile installs the key finalizer and completes fenced deletion.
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
		return ctrl.Result{}, fmt.Errorf("reconciler operation: %w", err)
	}
	base := obj.DeepCopy()
	obj.SetFinalizers(slices.DeleteFunc(obj.GetFinalizers(), func(s string) bool { return s == Finalizer }))
	return ctrl.Result{}, r.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// Setup registers the content-key reconciler with the shared manager.
func Setup(mgr ctrl.Manager, opts core.Options) error {
	if opts.ContentKeys == nil {
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return ctrl.NewControllerManagedBy(mgr).Named("content-keys").For(obj).Complete(&Reconciler{Client: mgr.GetClient(), Keys: opts.ContentKeys})
}
