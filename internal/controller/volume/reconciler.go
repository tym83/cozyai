// Package volume reconciles tenant-owned persistent storage in workload clusters.
package volume

import (
	"context"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/usage"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Reconciler struct {
	client.Client
	Resolver workload.ClusterResolver
	Recorder record.EventRecorder
}

func (r *Reconciler) SetupWithManager(m ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(m).For(&api.NetworkVolume{}).Complete(r)
}

// ClaimName is stable over stop/start and unique to the parent object lifetime.
func ClaimName(v *api.NetworkVolume) string { return "volume-" + string(v.UID) }

func Render(v *api.NetworkVolume, namespace string) *corev1.PersistentVolumeClaim {
	p := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: ClaimName(v), Namespace: namespace,
		Labels: core.Labels(v.Namespace, usage.ProductVolume, nil)}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: v.Spec.Size}},
	}}
	if v.Spec.StorageClass != "" {
		p.Spec.StorageClassName = core.Ptr(v.Spec.StorageClass)
	}
	return p
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var v api.NetworkVolume
	if err := r.Get(ctx, req.NamespacedName, &v); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cl, err := r.Resolver.Resolve(ctx, v.Namespace)
	if err != nil {
		if core.IsNoCluster(err) && v.DeletionTimestamp == nil {
			before := v.DeepCopy()
			v.Status.ObservedGeneration = v.Generation
			core.SetCondition(&v.Status.Conditions, v.Generation, api.ConditionReady, false, "NoWorkloadCluster", err.Error())
			return ctrl.Result{RequeueAfter: time.Minute}, r.Status().Patch(ctx, &v, client.MergeFrom(before))
		}
		return ctrl.Result{}, err
	}
	claim := Render(&v, cl.TenantNamespace)
	if v.DeletionTimestamp != nil {
		if !controllerutil.ContainsFinalizer(&v, api.FinalizerWorkload) {
			return ctrl.Result{}, nil
		}
		var existing corev1.PersistentVolumeClaim
		err := cl.Client.Get(ctx, client.ObjectKeyFromObject(claim), &existing)
		if err == nil {
			if err = core.DeleteIgnoreNotFound(ctx, cl.Client, &existing); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		before := v.DeepCopy()
		controllerutil.RemoveFinalizer(&v, api.FinalizerWorkload)
		return ctrl.Result{}, r.Patch(ctx, &v, client.MergeFrom(before))
	}
	if !controllerutil.ContainsFinalizer(&v, api.FinalizerWorkload) {
		before := v.DeepCopy()
		controllerutil.AddFinalizer(&v, api.FinalizerWorkload)
		if err := r.Patch(ctx, &v, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	before := v.DeepCopy()
	v.Status.ObservedGeneration = v.Generation
	v.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: cl.TenantNamespace}
	v.Status.ClaimName = claim.Name
	if err := core.Apply(ctx, cl.Client, claim); err != nil {
		v.Status.Phase = api.VolumeFailed
		core.SetCondition(&v.Status.Conditions, v.Generation, api.ConditionReady, false, "ProvisioningFailed", err.Error())
		if r.Recorder != nil {
			r.Recorder.Event(&v, corev1.EventTypeWarning, "ProvisioningFailed", err.Error())
		}
		if patchErr := r.Status().Patch(ctx, &v, client.MergeFrom(before)); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		return ctrl.Result{}, err
	}
	var current corev1.PersistentVolumeClaim
	if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(claim), &current); err != nil {
		return ctrl.Result{}, err
	}
	v.Status.Phase = api.VolumePending
	ready := current.Status.Phase == corev1.ClaimBound
	if ready {
		capacity := current.Status.Capacity[corev1.ResourceStorage]
		v.Status.Capacity = &capacity
		v.Status.Phase = api.VolumeBound
		if capacity.Cmp(v.Spec.Size) < 0 {
			v.Status.Phase = api.VolumeResizing
			ready = false
		}
	}
	core.SetCondition(&v.Status.Conditions, v.Generation, api.ConditionReady, ready, string(v.Status.Phase), "")
	if before.Status.Phase != v.Status.Phase && r.Recorder != nil {
		r.Recorder.Event(&v, corev1.EventTypeNormal, string(v.Status.Phase), "Persistent volume state changed")
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, r.Status().Patch(ctx, &v, client.MergeFrom(before))
}

// Setup registers the volume reconciler with the shared manager.
func Setup(mgr ctrl.Manager, opts core.Options) error {
	return (&Reconciler{Client: mgr.GetClient(), Resolver: opts.Resolver, Recorder: mgr.GetEventRecorderFor("cozyai-volume")}).SetupWithManager(mgr)
}
