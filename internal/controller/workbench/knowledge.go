package workbench

import (
	"context"
	"errors"
	"fmt"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const knowledgeFinalizer = "ai.aenix.io/knowledge-runtime"

type KnowledgeReconciler struct {
	client.Client
	Resolver  workload.ClusterResolver
	Namespace string
	Apply     func(context.Context, client.Client, client.Object) error
}

func setupKnowledge(mgr ctrl.Manager, opts core.Options) error {
	r := &KnowledgeReconciler{Client: mgr.GetClient(), Resolver: opts.Resolver, Namespace: opts.WithDefaults().ControllerNamespace, Apply: core.Apply}
	return ctrl.NewControllerManagedBy(mgr).Named("workbench-knowledge").For(&api.AIKnowledgeBase{}).Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.runtimeChanged)).Complete(r)
}
func (r *KnowledgeReconciler) runtimeChanged(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.Namespace || obj.GetName() != RuntimeConfigName {
		return nil
	}
	var list api.AIKnowledgeBaseList
	if r.List(ctx, &list) != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for _, k := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&k)})
	}
	return out
}
func (r *KnowledgeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var k api.AIKnowledgeBase
	if err := r.Get(ctx, req.NamespacedName, &k); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := k.DeepCopy()
	finish := func(runtimeReady bool, reason, message string) (ctrl.Result, error) {
		k.Status.ObservedGeneration = k.Generation
		core.SetCondition(&k.Status.Conditions, k.Generation, "RetrievalReady", runtimeReady, reason, message)
		// Ingestion has not been wired yet. Do not mistake a healthy retrieval pod
		// for completion of the declared knowledge sources and synchronization SLO.
		core.SetCondition(&k.Status.Conditions, k.Generation, "Ready", false, reason, message)
		if runtimeReady {
			core.SetCondition(&k.Status.Conditions, k.Generation, "Ready", false, "IngestionPending", "retrieval is available; source ingestion is not yet configured")
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.Status().Patch(ctx, &k, client.MergeFrom(before))
	}
	cl, err := r.Resolver.Resolve(ctx, k.Namespace)
	if err != nil {
		return finish(false, "NoAppCluster", "organization application cluster is unavailable")
	}
	if cl.Kind != workload.KindAppCluster || cl.TenantNamespace != k.Namespace {
		return finish(false, "WrongClusterKind", "knowledge runtime requires the organization's application cluster")
	}
	if !k.DeletionTimestamp.IsZero() {
		remaining, err := r.prune(ctx, cl.Client, &k, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		if remaining > 0 {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		controllerutil.RemoveFinalizer(&k, knowledgeFinalizer)
		return ctrl.Result{}, r.Patch(ctx, &k, client.MergeFrom(before))
	}
	if !controllerutil.ContainsFinalizer(&k, knowledgeFinalizer) {
		controllerutil.AddFinalizer(&k, knowledgeFinalizer)
		return ctrl.Result{RequeueAfter: time.Second}, r.Patch(ctx, &k, client.MergeFrom(before))
	}
	if suspended, _ := core.Suspension(&k, k.Spec.Suspended); suspended {
		if _, err := r.prune(ctx, cl.Client, &k, nil); err != nil {
			return ctrl.Result{}, err
		}
		return finish(false, "Suspended", "knowledge runtime removed; index data retained")
	}
	var provider corev1.ConfigMap
	err = r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: RuntimeConfigName}, &provider)
	var runtime KnowledgeRuntime
	if err == nil {
		runtime, err = parseKnowledgeRuntime(provider.Data[k.Namespace+".json"])
	}
	if err != nil {
		// Losing provider authorization must not leave the previous service running.
		if _, cleanupErr := r.prune(ctx, cl.Client, &k, nil); cleanupErr != nil {
			return ctrl.Result{}, cleanupErr
		}
		return finish(false, "RuntimeUnavailable", "valid provider runtime configuration is required")
	}
	// Retire the pre-audit Deployment before exposing the durable runtime.
	// Only this knowledge UID's owned resources can be removed.
	if n, err := core.PruneList(ctx, cl.Client, &appsv1.DeploymentList{}, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: "true"}, nil); err != nil {
		return ctrl.Result{}, err
	} else if n > 0 {
		return finish(false, "AuditMigration", "retiring runtime without persistent audit")
	}
	// StatefulSet PVCs survive restarts and suspension. Never attach another
	// owner's retained spool or silently change its encryption/storage class.
	for ordinal := 0; ordinal < 2; ordinal++ {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metadata(&k, fmt.Sprintf("audit-spool-%s-%d", knowledgeName(&k), ordinal))}
		if err := checkKnowledgeOwner(ctx, cl.Client, pvc, &k); err != nil {
			return finish(false, "OwnershipConflict", err.Error())
		}
		if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err == nil {
			if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != runtime.AuditStorageClass || !pvc.DeletionTimestamp.IsZero() {
				return finish(false, "AuditStorageConflict", "retained audit volume requires an explicit storage migration")
			}
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	desired, job := renderKnowledge(&k, runtime)
	desired = append(desired, job)
	// Validate ownership of the entire plan before changing any derived object.
	for _, object := range desired {
		if err := checkKnowledgeOwner(ctx, cl.Client, object, &k); err != nil {
			return finish(false, "OwnershipConflict", err.Error())
		}
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k.Namespace, Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: k.Namespace, "pod-security.kubernetes.io/enforce": "baseline"}}}
	if err := r.Apply(ctx, cl.Client, namespace); err != nil {
		return ctrl.Result{}, err
	}
	// NetworkPolicy precedes both the privileged initializer and serving pods.
	for _, i := range []int{1, 0, 2, 3} {
		if err := r.Apply(ctx, cl.Client, desired[i]); err != nil {
			return ctrl.Result{}, err
		}
	}
	liveJob := &batchv1.Job{}
	err = cl.Client.Get(ctx, client.ObjectKeyFromObject(job), liveJob)
	if apierrors.IsNotFound(err) {
		if err := core.DeleteIgnoreNotFound(ctx, cl.Client, desired[4]); err != nil {
			return ctrl.Result{}, err
		}
		// Jobs are immutable; create once. Concurrent reconciles may race safely.
		if err = cl.Client.Create(ctx, job, client.FieldOwner(api.FieldManagerController)); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		return finish(false, "IndexInitializing", "waiting for collection and ACL indexes")
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	done := false
	for _, condition := range liveJob.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			if err := core.DeleteIgnoreNotFound(ctx, cl.Client, desired[4]); err != nil {
				return ctrl.Result{}, err
			}
			return finish(false, "IndexInitializationFailed", "inspect the organization index Job; schema mismatches require explicit migration")
		}
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			done = true
		}
	}
	if !done {
		if err := core.DeleteIgnoreNotFound(ctx, cl.Client, desired[4]); err != nil {
			return ctrl.Result{}, err
		}
		return finish(false, "IndexInitializing", "waiting for collection and ACL indexes")
	}
	deployment := desired[4].(*appsv1.StatefulSet)
	if err := r.Apply(ctx, cl.Client, deployment); err != nil {
		return ctrl.Result{}, err
	}
	keep := map[string]bool{job.Name: true}
	if _, err := core.PruneList(ctx, cl.Client, &batchv1.JobList{}, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: "true"}, keep); err != nil {
		return ctrl.Result{}, err
	}
	var live appsv1.StatefulSet
	if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(deployment), &live); err != nil {
		return ctrl.Result{}, err
	}
	k.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: k.Namespace}
	k.Status.URL = fmt.Sprintf("https://%s.%s.svc:8443", knowledgeName(&k), k.Namespace)
	if live.Status.ObservedGeneration != live.Generation || live.Status.UpdatedReplicas != 2 || live.Status.ReadyReplicas != 2 || live.Status.CurrentRevision != live.Status.UpdateRevision {
		return finish(false, "Deploying", "waiting for current retrieval replicas and mTLS readiness")
	}
	return finish(true, "RetrievalAvailable", "retrieval and index runtime are ready")
}
func checkKnowledgeOwner(ctx context.Context, c client.Client, obj client.Object, k *api.AIKnowledgeBase) error {
	old := obj.DeepCopyObject().(client.Object)
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), old)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if old.GetLabels()[knowledgeOwner] != string(k.UID) || old.GetLabels()[api.LabelManaged] != "true" {
		return errors.New("derived resource belongs to another owner")
	}
	return nil
}
func (r *KnowledgeReconciler) prune(ctx context.Context, c client.Client, k *api.AIKnowledgeBase, keep map[string]bool) (int, error) {
	count := 0
	// Drop the route and serving pods first. No Secret, PVC or namespace is deleted.
	for _, list := range []client.ObjectList{&corev1.ServiceList{}, &appsv1.DeploymentList{}, &appsv1.StatefulSetList{}, &batchv1.JobList{}, &corev1.ConfigMapList{}, &policyv1.PodDisruptionBudgetList{}, &netv1.NetworkPolicyList{}} {
		n, err := core.PruneList(ctx, c, list, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: "true"}, keep)
		if err != nil {
			return count, err
		}
		count += n
	}
	return count, nil
}
