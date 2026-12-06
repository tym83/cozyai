package workbench

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
)

const knowledgeFinalizer = "ai.aenix.io/knowledge-runtime"

// KnowledgeReconciler reconciles organization knowledge runtimes in their AppCluster.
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

// Reconcile maintains ownership, isolation and readiness of a knowledge runtime.
func (r *KnowledgeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var k api.AIKnowledgeBase
	if err := r.Get(ctx, req.NamespacedName, &k); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := k.DeepCopy()
	core.SetCondition(&k.Status.Conditions, k.Generation, "IngestionRuntimeReady", false, "IngestionPending", "ingestion worker runtime is not available")
	requeue := 30 * time.Second
	finish := func(runtimeReady bool, reason, message string) (ctrl.Result, error) {
		k.Status.ObservedGeneration = k.Generation
		core.SetCondition(&k.Status.Conditions, k.Generation, "RetrievalReady", runtimeReady, reason, message)
		// Ingestion probes include current-revision durable synchronization.
		// The condition is reset each pass and only restored by current replicas.
		core.SetCondition(&k.Status.Conditions, k.Generation, "Ready", false, reason, message)
		if runtimeReady {
			core.SetCondition(&k.Status.Conditions, k.Generation, "Ready", false, "IngestionPending", "retrieval is available; waiting for current source synchronization")
			condition := meta.FindStatusCondition(k.Status.Conditions, "IngestionRuntimeReady")
			if condition != nil && condition.ObservedGeneration == k.Generation && condition.Status == metav1.ConditionTrue {
				core.SetCondition(&k.Status.Conditions, k.Generation, "Ready", true, "Synchronized", "current retrieval replicas and source synchronization are ready")
			}
		}
		return ctrl.Result{RequeueAfter: requeue}, r.Status().Patch(ctx, &k, client.MergeFrom(before))
	}
	cl, err := r.Resolver.Resolve(ctx, k.Namespace)
	if err != nil {
		return finish(false, "NoAppCluster", "organization application cluster is unavailable")
	}
	if cl.Kind != workload.KindAppCluster || cl.TenantNamespace != k.Namespace {
		return finish(false, "WrongClusterKind", "knowledge runtime requires the organization's application cluster")
	}
	if !k.DeletionTimestamp.IsZero() {
		return r.finalizeKnowledge(ctx, cl, &k, before)
	}
	if !controllerutil.ContainsFinalizer(&k, knowledgeFinalizer) {
		controllerutil.AddFinalizer(&k, knowledgeFinalizer)
		return ctrl.Result{RequeueAfter: time.Second}, r.Patch(ctx, &k, client.MergeFrom(before))
	}
	if suspended, _ := core.Suspension(&k, k.Spec.Suspended); suspended {
		if _, err := r.prune(ctx, cl, &k); err != nil {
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
		if _, cleanupErr := r.prune(ctx, cl, &k); cleanupErr != nil {
			return ctrl.Result{}, cleanupErr
		}
		return finish(false, "RuntimeUnavailable", "valid provider runtime configuration is required")
	}
	if len(runtime.Ingestion) > 0 {
		requeue = 5 * time.Second
	}
	return r.reconcileKnowledgeRuntime(ctx, cl, &k, runtime, finish)
}

type knowledgeFinish func(bool, string, string) (ctrl.Result, error)

func (r *KnowledgeReconciler) finalizeKnowledge(ctx context.Context, cl *workload.Cluster, k, before *api.AIKnowledgeBase) (ctrl.Result, error) {
	remaining, err := r.prune(ctx, cl, k)
	if err != nil {
		return ctrl.Result{}, err
	}
	if remaining > 0 {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	controllerutil.RemoveFinalizer(k, knowledgeFinalizer)
	return ctrl.Result{}, r.Patch(ctx, k, client.MergeFrom(before))
}

func (r *KnowledgeReconciler) reconcileKnowledgeRuntime(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase, runtime KnowledgeRuntime, finish knowledgeFinish) (ctrl.Result, error) {
	// Retire the pre-audit Deployment before exposing the durable runtime.
	// Only this knowledge UID's owned resources can be removed.
	if n, err := core.PruneList(ctx, cl.Client, &appsv1.DeploymentList{}, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: labelTrue}, nil); err != nil {
		return ctrl.Result{}, fmt.Errorf("knowledge: prune list: %w", err)
	} else if n > 0 {
		return finish(false, "AuditMigration", "retiring runtime without persistent audit")
	}
	if err := checkAuditSpools(ctx, cl.Client, k, runtime); err != nil {
		return finishKnowledgeProblem(err, finish)
	}
	desired, job := renderKnowledge(k, runtime)
	desired = append(desired, job)

	ingestionConfigMap, migration, err := r.planIngestion(ctx, cl, k, runtime)
	if err != nil {
		return finishKnowledgeProblem(err, finish)
	}
	if migration != nil {
		desired = append(desired, ingestionConfigMap, migration)
	}
	// Validate ownership of the entire plan before changing any derived object.
	for _, object := range desired {
		if err := checkKnowledgeOwner(ctx, cl.Client, object, k); err != nil {
			return finish(false, "OwnershipConflict", err.Error())
		}
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k.Namespace, Labels: map[string]string{api.LabelManaged: labelTrue, api.LabelTenant: k.Namespace, "pod-security.kubernetes.io/enforce": "baseline"}}}
	if err := r.Apply(ctx, cl.Client, namespace); err != nil {
		return ctrl.Result{}, err
	}
	// NetworkPolicy precedes both the privileged initializer and serving pods.
	for _, i := range []int{1, 0, 2, 3} {
		if err := r.Apply(ctx, cl.Client, desired[i]); err != nil {
			return ctrl.Result{}, err
		}
	}
	ready, reason, message, err := ensureKnowledgeIndex(ctx, cl.Client, job, desired[4])
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return finish(false, reason, message)
	}

	keep := map[string]bool{job.Name: true, knowledgeName(k): true}

	if err := r.reconcileMigration(ctx, cl.Client, ingestionConfigMap, migration); err != nil {
		return finishKnowledgeProblem(err, finish)
	}
	if migration != nil {
		keep[migration.Name] = true
	}
	if err := r.deployIngestionWorker(ctx, cl.Client, k, runtime); err != nil {
		return finishKnowledgeProblem(err, finish)
	}
	return r.serveKnowledge(ctx, cl, k, desired[4], keep, finish)
}

func (r *KnowledgeReconciler) serveKnowledge(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase, serving client.Object, keep map[string]bool, finish knowledgeFinish) (ctrl.Result, error) {
	deployment, ok := serving.(*appsv1.StatefulSet)
	if !ok {
		return ctrl.Result{}, errors.New("invalid retrieval workload plan")
	}
	if err := r.Apply(ctx, cl.Client, deployment); err != nil {
		return ctrl.Result{}, err
	}
	if _, err := core.PruneList(ctx, cl.Client, &batchv1.JobList{}, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: labelTrue}, keep); err != nil {
		return ctrl.Result{}, fmt.Errorf("knowledge: prune list: %w", err)
	}
	if _, err := core.PruneList(ctx, cl.Client, &corev1.ConfigMapList{}, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: labelTrue}, keep); err != nil {
		return ctrl.Result{}, fmt.Errorf("knowledge: prune configuration: %w", err)
	}
	var live appsv1.StatefulSet
	if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(deployment), &live); err != nil {
		return ctrl.Result{}, err
	}
	k.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: k.Namespace}
	k.Status.URL = fmt.Sprintf("https://%s.%s.svc:8443", knowledgeName(k), k.Namespace)
	if live.Status.ObservedGeneration != live.Generation || live.Status.UpdatedReplicas != 2 || live.Status.ReadyReplicas != 2 || live.Status.CurrentRevision != live.Status.UpdateRevision {
		return finish(false, "Deploying", "waiting for current retrieval replicas and mTLS readiness")
	}
	return finish(true, "RetrievalAvailable", "retrieval and index runtime are ready")
}

func checkKnowledgeOwner(ctx context.Context, c client.Client, obj client.Object, k *api.AIKnowledgeBase) error {
	old, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return errors.New("invalid knowledge resource type")
	}
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), old)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if old.GetLabels()[knowledgeOwner] != string(k.UID) || old.GetLabels()[api.LabelManaged] != labelTrue {
		return errors.New("derived resource belongs to another owner")
	}
	return nil
}

func (r *KnowledgeReconciler) prune(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase) (int, error) {
	c := cl.Client
	count, stopErr := stopIngestionWorker(ctx, c, k)
	if stopErr != nil {
		return count, stopErr
	}
	// Drop the route and serving pods first. No Secret, PVC or namespace is deleted.
	for _, list := range []client.ObjectList{&corev1.ServiceList{}, &appsv1.DeploymentList{}, &appsv1.StatefulSetList{}, &batchv1.JobList{}, &corev1.ConfigMapList{}, &policyv1.PodDisruptionBudgetList{}, &netv1.NetworkPolicyList{}} {
		n, err := core.PruneList(ctx, c, list, k.Namespace, map[string]string{knowledgeOwner: string(k.UID), api.LabelManaged: labelTrue}, nil)
		if err != nil {
			return count, fmt.Errorf("knowledge: prune list: %w", err)
		}
		count += n
	}
	pending, err := stopKnowledgeParser(ctx, cl, k)
	return count + pending, err
}

func checkAuditSpools(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase, c KnowledgeRuntime) error {
	return checkNamedAuditSpools(ctx, cl, k, c, knowledgeName(k))
}

func ensureKnowledgeIndex(ctx context.Context, cl client.Client, job *batchv1.Job, serving client.Object) (bool, string, string, error) {
	liveJob := &batchv1.Job{}
	err := cl.Get(ctx, client.ObjectKeyFromObject(job), liveJob)
	if apierrors.IsNotFound(err) {
		if err := core.DeleteIgnoreNotFound(ctx, cl, serving); err != nil {
			return false, "", "", fmt.Errorf("knowledge: delete ignore not found: %w", err)
		}
		// Jobs are immutable; create once. Concurrent reconciles may race safely.
		if err = cl.Create(ctx, job, client.FieldOwner(api.FieldManagerController)); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, "", "", err
		}
		return false, "IndexInitializing", "waiting for collection and ACL indexes", nil
	}
	if err != nil {
		return false, "", "", err
	}
	done := false
	for _, condition := range liveJob.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			if err := core.DeleteIgnoreNotFound(ctx, cl, serving); err != nil {
				return false, "", "", fmt.Errorf("knowledge: delete ignore not found: %w", err)
			}
			return false, "IndexInitializationFailed", "inspect the organization index Job; schema mismatches require explicit migration", nil
		}
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			done = true
		}
	}
	if !done {
		if err := core.DeleteIgnoreNotFound(ctx, cl, serving); err != nil {
			return false, "", "", fmt.Errorf("knowledge: delete ignore not found: %w", err)
		}
		return false, "IndexInitializing", "waiting for collection and ACL indexes", nil
	}
	return true, "", "", nil
}

type knowledgeStatusError struct{ reason, message string }

func (p *knowledgeStatusError) Error() string { return p.message }
func finishKnowledgeProblem(err error, finish knowledgeFinish) (ctrl.Result, error) {
	if problem, ok := errors.AsType[*knowledgeStatusError](err); ok {
		return finish(false, problem.reason, problem.message)
	}
	return ctrl.Result{}, err
}

func ensureIngestionMigration(ctx context.Context, cl client.Client, desired *batchv1.Job) (bool, error) {
	var live batchv1.Job
	err := cl.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := cl.Create(ctx, desired, client.FieldOwner(api.FieldManagerController)); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("ingestion: create migration: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ingestion: get migration: %w", err)
	}
	for _, condition := range live.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return false, &knowledgeStatusError{reason: "IngestionMigrationFailed", message: "organization ingestion schema migration failed"}
		}
	}
	for _, condition := range live.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true, nil
		}
	}
	return false, nil
}

func (r *KnowledgeReconciler) planIngestion(ctx context.Context, cl *workload.Cluster, k *api.AIKnowledgeBase, runtime KnowledgeRuntime) (*corev1.ConfigMap, *batchv1.Job, error) {
	if len(runtime.Ingestion) == 0 {
		workers, err := stopIngestionWorker(ctx, cl.Client, k)
		if err != nil {
			return nil, nil, err
		}
		pending, err := stopKnowledgeParser(ctx, cl, k)
		if err != nil {
			return nil, nil, err
		}
		if pending+workers > 0 {
			return nil, nil, &knowledgeStatusError{reason: "ParserCleanup", message: "waiting for revoked parser reservations to be removed"}
		}
		return nil, nil, nil
	}
	cm, job, err := renderIngestionMigration(k, runtime)
	if err != nil {
		if _, cleanupErr := r.prune(ctx, cl, k); cleanupErr != nil {
			return nil, nil, cleanupErr
		}
		return nil, nil, &knowledgeStatusError{reason: "IngestionUnauthorized", message: "provider approval must match every declared source and knowledge UID"}
	}
	_, desired, err := renderIngestionWorker(k, runtime)
	if err != nil {
		return nil, nil, err
	}
	if err := retireChangedIngestion(ctx, cl.Client, k, desired); err != nil {
		return nil, nil, err
	}
	config, err := ingestionConfig(k, runtime)
	if err != nil {
		return nil, nil, err
	}
	if err := syncKnowledgeParser(ctx, cl, k, config); err != nil {
		return nil, nil, err
	}
	return cm, job, nil
}

func (r *KnowledgeReconciler) reconcileMigration(ctx context.Context, cl client.Client, cm *corev1.ConfigMap, job *batchv1.Job) error {
	if job == nil {
		return nil
	}
	if err := r.Apply(ctx, cl, cm); err != nil {
		return err
	}
	ready, err := ensureIngestionMigration(ctx, cl, job)
	if err != nil {
		return err
	}
	if !ready {
		return &knowledgeStatusError{reason: "IngestionMigrating", message: "waiting for organization ingestion schema migration"}
	}
	return nil
}
