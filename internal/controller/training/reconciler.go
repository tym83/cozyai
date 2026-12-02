package training

import (
	"context"
	"fmt"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Reconciler struct {
	client.Client
	Options core.Options
}

func Setup(mgr ctrl.Manager, opts core.Options) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.AITrainingJob{}).Complete(&Reconciler{Client: mgr.GetClient(), Options: opts.WithDefaults()})
}
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var j api.AITrainingJob
	if err := r.Get(ctx, req.NamespacedName, &j); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := j.DeepCopy()
	finish := func(phase, reason, message string) (ctrl.Result, error) {
		j.Status.ObservedGeneration = j.Generation
		j.Status.Phase = phase
		core.SetCondition(&j.Status.Conditions, j.Generation, api.ConditionReady, phase == "Complete", reason, message)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.Status().Patch(ctx, &j, client.MergeFrom(before))
	}
	cl, err := r.Options.Resolver.Resolve(ctx, j.Namespace)
	if err != nil {
		if core.IsNoCluster(err) && j.DeletionTimestamp == nil {
			return finish("Pending", "NoWorkloadCluster", "Waiting for workload cluster")
		}
		return ctrl.Result{}, err
	}
	if j.Status.Workload.Cluster != "" && (j.Status.Workload.Cluster != cl.Name || j.Status.Workload.Namespace != cl.TenantNamespace) {
		return finish("Pending", "PlacementChanged", "Restore original workload cluster before moving or deleting this job")
	}
	tj := core.Object(trainGVK, cl.TenantNamespace, Name(&j))
	err = cl.Client.Get(ctx, client.ObjectKeyFromObject(tj), tj)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		if meta.IsNoMatchError(err) && j.DeletionTimestamp == nil {
			return finish("Pending", "DependencyUnavailable", "Install compatible Kubeflow Trainer CRDs and controllers in the workload cluster")
		}
		return ctrl.Result{}, err
	}
	suspended, reason := core.Suspension(&j, j.Spec.Suspended)
	// Deleting the TrainJob lets Trainer remove the JobSet. The immutable runtime
	// and S3 checkpoint remain across suspension; resume creates a fresh queue entry.
	if j.DeletionTimestamp != nil || suspended {
		if exists {
			if err := core.DeleteIgnoreNotFound(ctx, cl.Client, tj); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// Wait for all descendant pods, including metering finalizers, before resuming.
		var pods corev1.PodList
		if err := cl.Client.List(ctx, &pods, client.InNamespace(cl.TenantNamespace), client.MatchingLabels{"ai.aenix.io/training-uid": string(j.UID)}); err != nil {
			return ctrl.Result{}, err
		}
		if len(pods.Items) > 0 {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if j.DeletionTimestamp != nil {
			if err := core.DeleteIgnoreNotFound(ctx, cl.Client, core.Object(runtimeGVK, cl.TenantNamespace, Name(&j))); err != nil {
				return ctrl.Result{}, err
			}
			if err := core.DeleteIgnoreNotFound(ctx, cl.Client, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: Name(&j), Namespace: cl.TenantNamespace}}); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(&j, api.FinalizerWorkload)
			return ctrl.Result{}, r.Patch(ctx, &j, client.MergeFrom(before))
		}
		core.SetSuspended(&j.Status.Conditions, j.Generation, true, reason)
		if before.Status.Phase == "Complete" || before.Status.Phase == "Failed" {
			return finish(before.Status.Phase, reason, "Terminal job stopped; committed checkpoints retained")
		}
		return finish("Suspended", reason, "Training stopped; committed checkpoints retained")
	}
	if !controllerutil.ContainsFinalizer(&j, api.FinalizerWorkload) {
		controllerutil.AddFinalizer(&j, api.FinalizerWorkload)
		if err := r.Patch(ctx, &j, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		before = j.DeepCopy()
	}
	j.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: cl.TenantNamespace}
	if before.Status.Workload.Cluster == "" {
		// Persist placement before any remote side effect, including a crash between
		// creating the TrainJob and writing its first observed status.
		if err := r.Status().Patch(ctx, &j, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		before = j.DeepCopy()
	}
	core.SetSuspended(&j.Status.Conditions, j.Generation, false, "")
	if j.Status.Phase == "Complete" || j.Status.Phase == "Failed" {
		return finish(j.Status.Phase, j.Status.Phase, "Terminal job; create a new AITrainingJob to retrain")
	}
	if exists {
		compute, err := core.ResolveCompute(ctx, r.Client, &j.Spec.Task.GPU, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		rt, _, err := Render(&j, cl.TenantNamespace, compute)
		if err != nil {
			return ctrl.Result{}, err
		}
		policy, err := NetworkPolicy(&j, cl.TenantNamespace, r.Options)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, obj := range []client.Object{rt, policy} {
			if err := core.Apply(ctx, cl.Client, obj); err != nil {
				return ctrl.Result{}, err
			}
		}
		if tj.GetDeletionTimestamp() != nil {
			return finish("Pending", "Stopping", "Waiting for previous attempt to terminate")
		}
		conditions, _, _ := unstructured.NestedSlice(tj.Object, "status", "conditions")
		phase := "Queued"
		for _, v := range conditions {
			c, ok := v.(map[string]any)
			if !ok || c["status"] != "True" {
				continue
			}
			switch c["type"] {
			case "Complete":
				return finish("Complete", "Complete", "Training completed")
			case "Failed":
				return finish("Failed", "TrainingFailed", "Inspect TrainJob conditions")
			case "Running":
				phase = "Running"
			}
		}
		return finish(phase, phase, "Observed Kubeflow TrainJob")
	}
	// No overlap with pods from a deleted attempt, even if Kueue has free quota.
	var pods corev1.PodList
	if err := cl.Client.List(ctx, &pods, client.InNamespace(cl.TenantNamespace), client.MatchingLabels{"ai.aenix.io/training-uid": string(j.UID)}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) > 0 {
		return finish("Pending", "Stopping", "Waiting for previous attempt pods")
	}
	if err := validateInputs(ctx, cl.Client, cl.TenantNamespace, j.Spec.Task); err != nil {
		return finish("Pending", "InputsUnavailable", err.Error())
	}
	compute, err := core.ResolveCompute(ctx, r.Client, &j.Spec.Task.GPU, nil)
	if err != nil {
		return finish("Pending", "NoCapacity", err.Error())
	}
	if r.Options.Admitter == nil {
		return finish("Pending", "AdmissionUnavailable", "Meter admission is required")
	}
	response, err := r.Options.Admitter.Admit(ctx, core.AdmissionRequest{Tenant: j.Namespace, Product: "gpu-pod", GPUClass: j.Spec.Task.GPU.Class, GPUCount: compute.GPUCount * j.Spec.Task.Nodes, CapacityClass: "interruptible", CPUMillis: compute.Resources.Requests.Cpu().MilliValue() * int64(j.Spec.Task.Nodes), MemoryBytes: compute.Resources.Requests.Memory().Value() * int64(j.Spec.Task.Nodes)})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !response.Allowed {
		return finish("Pending", "QuotaExceeded", response.Reason)
	}
	rt, newJob, err := Render(&j, cl.TenantNamespace, compute)
	if err != nil {
		return finish("Failed", "InvalidConfiguration", err.Error())
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	policy, err := NetworkPolicy(&j, cl.TenantNamespace, r.Options)
	if err != nil {
		return finish("Pending", "NetworkConfiguration", err.Error())
	}
	if err := core.Apply(ctx, cl.Client, policy); err != nil {
		return ctrl.Result{}, err
	}
	if err := core.Apply(ctx, cl.Client, rt); err != nil {
		return ctrl.Result{}, err
	}
	// Create only: applying suspend=false would bypass Kueue; applying true would
	// continuously evict admitted work. Kueue owns all subsequent scheduling changes.
	if err := cl.Client.Create(ctx, newJob, client.FieldOwner(api.FieldManagerController)); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	return finish("Queued", "Queued", "Waiting for Kueue admission")
}
func validateInputs(ctx context.Context, c client.Reader, ns string, t api.TrainingTask) error {
	var config corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: t.ConfigMap}, &config); err != nil {
		return fmt.Errorf("training ConfigMap unavailable")
	}
	if config.Immutable == nil || !*config.Immutable || config.Data["train.yaml"] == "" {
		return fmt.Errorf("training ConfigMap must be immutable and contain train.yaml")
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: t.Checkpoint.Secret}, &secret); err != nil {
		return fmt.Errorf("checkpoint Secret unavailable")
	}
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if len(secret.Data[k]) == 0 {
			return fmt.Errorf("checkpoint Secret missing required key %s", k)
		}
	}
	return nil
}
