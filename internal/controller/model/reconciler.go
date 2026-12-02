package model

import (
	"context"
	"fmt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Reconciler struct {
	client.Client
	Recorder      record.EventRecorder
	Options       core.Options
	ClusterScoped bool
}

func Setup(mgr ctrl.Manager, opts core.Options) error {
	for _, cluster := range []bool{false, true} {
		var obj client.Object = &api.Model{}
		if cluster {
			obj = &api.ClusterModel{}
		}
		r := &Reconciler{Client: mgr.GetClient(), Recorder: mgr.GetEventRecorderFor("cozyai-model"), Options: opts, ClusterScoped: cluster}
		if err := ctrl.NewControllerManagedBy(mgr).For(obj).Complete(r); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var obj client.Object
	var spec *api.ModelSpec
	var status *api.ModelStatus
	if r.ClusterScoped {
		m := &api.ClusterModel{}
		obj = m
		spec = &m.Spec
		status = &m.Status
	} else {
		m := &api.Model{}
		obj = m
		spec = &m.Spec
		status = &m.Status
	}
	if err := r.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	oldConditions := append([]metav1.Condition(nil), status.Conditions...)
	before := obj.DeepCopyObject().(client.Object)
	tenant := obj.GetNamespace()
	var cl *workload.Cluster
	var err error
	if r.ClusterScoped {
		tenant = r.Options.ProviderNamespace
		management := r.Options.Management
		if management == nil {
			management = r.Client
		}
		cl = &workload.Cluster{Name: "management", TenantNamespace: tenant, Client: management}
	} else {
		cl, err = r.Options.Resolver.Resolve(ctx, tenant)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	name := "model-" + string(obj.GetUID())
	job := &batchv1.Job{}
	key := client.ObjectKey{Name: name, Namespace: cl.TenantNamespace}
	if obj.GetDeletionTimestamp() != nil {
		if !controllerutil.ContainsFinalizer(obj, api.FinalizerWorkload) {
			return ctrl.Result{}, nil
		}
		err = cl.Client.Get(ctx, key, job)
		if err == nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, core.DeleteIgnoreNotFound(ctx, cl.Client, job)
		}
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		controllerutil.RemoveFinalizer(obj, api.FinalizerWorkload)
		return ctrl.Result{}, r.Patch(ctx, obj, client.MergeFrom(before))
	}
	if !controllerutil.ContainsFinalizer(obj, api.FinalizerWorkload) {
		controllerutil.AddFinalizer(obj, api.FinalizerWorkload)
		if err := r.Patch(ctx, obj, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		before = obj.DeepCopyObject().(client.Object)
	}
	status.ObservedGeneration = obj.GetGeneration()
	// Public provider models must never enable remote code or unsafe formats.
	if r.ClusterScoped && (spec.TrustRemoteCode || (spec.Format != "" && spec.Format != "safetensors")) {
		status.Phase = api.ModelRejected
		core.SetCondition(&status.Conditions, obj.GetGeneration(), api.ConditionReady, false, "UnsafeProviderModel", "Provider models require safetensors without remote code")
		return ctrl.Result{}, r.Status().Patch(ctx, obj, client.MergeFrom(before))
	}
	if status.StorageURI != "" {
		result, err := storedResult(*status, r.Options.ModelBucket, *spec)
		if err != nil {
			status.Phase = api.ModelFailed
			core.SetCondition(&status.Conditions, obj.GetGeneration(), api.ConditionReady, false, "InvalidStoredArtifact", err.Error())
		} else if err := r.approveResult(ctx, obj, *spec, status, tenant, result); err != nil {
			return ctrl.Result{}, err
		}
		err = r.Status().Patch(ctx, obj, client.MergeFrom(before))
		if err == nil {
			core.RecordConditions(r.Recorder, obj, oldConditions, status.Conditions)
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, err
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	err = cl.Client.Get(ctx, key, job)
	if apierrors.IsNotFound(err) {
		if !r.ClusterScoped {
			if err := ProjectSourceSecrets(ctx, r.Client, cl.Client, tenant, *spec); err != nil {
				return ctrl.Result{}, err
			}
		}
		job, err = RenderJob(name, cl.TenantNamespace, tenant, r.Options.Images.Downloader, *spec)
		if err != nil {
			return ctrl.Result{}, err
		}
		approved, err := r.approvedCodeDigest(ctx, tenant, obj.GetName(), status.Digest)
		if err != nil {
			return ctrl.Result{}, err
		}
		if approved != "" {
			job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "APPROVED_CODE_DIGEST", Value: approved})
		}
		ConfigureJob(job, r.Options)
		if err = core.Apply(ctx, cl.Client, job); err != nil {
			return ctrl.Result{}, err
		}
	} else if err != nil {
		return ctrl.Result{}, err
	}
	status.Phase = api.ModelDownloading
	reason := "Downloading"
	if job.Status.Failed > 0 {
		status.Phase = api.ModelFailed
		reason = "DownloadFailed"
		digest, err := pendingCodeDigest(ctx, cl.Client, job)
		if err != nil {
			return ctrl.Result{}, err
		}
		if digest != "" {
			status.Digest = digest
			status.Phase = api.ModelRejected
			reason = "RemoteCodeApprovalRequired"
			approved, err := r.approvedCodeDigest(ctx, tenant, obj.GetName(), digest)
			if err != nil {
				return ctrl.Result{}, err
			}
			if approved != "" {
				if err := core.DeleteIgnoreNotFound(ctx, cl.Client, job); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
	}
	if job.Status.Succeeded > 0 {
		status.Phase = api.ModelScanning
		reason = "AwaitingVerifiedResult"
	}
	core.SetCondition(&status.Conditions, obj.GetGeneration(), api.ConditionDownloaded, job.Status.Succeeded > 0, reason, fmt.Sprintf("Download job %s/%s", key.Namespace, key.Name))
	core.SetCondition(&status.Conditions, obj.GetGeneration(), api.ConditionReady, false, reason, "Model is not approved for serving")
	if job.Status.Succeeded > 0 {
		if err := r.applyResult(ctx, cl.Client, job, obj, *spec, status, tenant); err != nil {
			status.Phase = api.ModelFailed
			core.SetCondition(&status.Conditions, obj.GetGeneration(), api.ConditionReady, false, "InvalidPipelineResult", err.Error())
		}
	}
	err = r.Status().Patch(ctx, obj, client.MergeFrom(before))
	if err == nil {
		core.RecordConditions(r.Recorder, obj, oldConditions, status.Conditions)
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, err
}
