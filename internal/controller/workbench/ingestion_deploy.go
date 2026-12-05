package workbench

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
)

func ingestionPodLabels(k *api.AIKnowledgeBase) map[string]string {
	return map[string]string{knowledgeOwner: string(k.UID), componentLabel: ingestionComponent}
}

func removeIngestionObject(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase, obj client.Object) (int, error) {
	obj.SetName(knowledgeName(k) + "-ingest")
	obj.SetNamespace(k.Namespace)
	if err := checkKnowledgeOwner(ctx, cl, obj, k); err != nil {
		return 0, err
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("ingestion: inspect resource retirement: %w", err)
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return 1, nil
	}
	uid, version := obj.GetUID(), obj.GetResourceVersion()
	if err := cl.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) {
		return 1, fmt.Errorf("ingestion: retire resource: %w", err)
	}
	return 1, nil
}

func ingestionPodsRemaining(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase) (int, error) {
	var pods corev1.PodList
	if err := cl.List(ctx, &pods, client.InNamespace(k.Namespace), client.MatchingLabels(ingestionPodLabels(k))); err != nil {
		return 0, fmt.Errorf("ingestion: inspect draining workers: %w", err)
	}
	return len(pods.Items), nil
}

// Request creation is revoked before stopping Pods or removing request admission.
// Retained audit volumes and source/database Secrets are never deleted.
func stopIngestionWorker(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase) (int, error) {
	count := 0
	var failures []error
	for _, obj := range []client.Object{&rbacv1.RoleBinding{}, &appsv1.StatefulSet{}, &corev1.ServiceAccount{}, &rbacv1.Role{}, &corev1.Service{}, &policyv1.PodDisruptionBudget{}} {
		n, err := removeIngestionObject(ctx, cl, k, obj)
		count += n
		if err != nil {
			failures = append(failures, err)
		}
	}
	pods, err := ingestionPodsRemaining(ctx, cl, k)
	return count + pods, errors.Join(append(failures, err)...)
}

func retireChangedIngestion(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase, desired *appsv1.StatefulSet) error {
	if err := checkKnowledgeOwner(ctx, cl, desired, k); err != nil {
		return err
	}
	var live appsv1.StatefulSet
	if err := cl.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("ingestion: inspect current workers: %w", err)
	}
	if live.Spec.Template.Annotations["ai.aenix.io/config-revision"] == desired.Spec.Template.Annotations["ai.aenix.io/config-revision"] && live.DeletionTimestamp.IsZero() {
		return nil
	}
	_, revokeErr := removeIngestionObject(ctx, cl, k, &rbacv1.RoleBinding{})
	pending := &knowledgeStatusError{reason: "IngestionDraining", message: "waiting for workers using superseded configuration to stop"}
	if !live.DeletionTimestamp.IsZero() {
		return errors.Join(revokeErr, pending)
	}
	if live.Spec.Replicas == nil || *live.Spec.Replicas != 0 {
		before := live.DeepCopy()
		live.Spec.Replicas = new(int32(0))
		if err := cl.Patch(ctx, &live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("ingestion: stop superseded workers: %w", err)
		}
		return errors.Join(revokeErr, pending)
	}
	if revokeErr != nil {
		return revokeErr
	}
	pods, err := ingestionPodsRemaining(ctx, cl, k)
	if err != nil {
		return err
	}
	if pods > 0 || live.Status.Replicas > 0 {
		return pending
	}
	return nil
}

func (r *KnowledgeReconciler) deployIngestionWorker(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase, c KnowledgeRuntime) error {
	if len(c.Ingestion) == 0 {
		return nil
	}
	objects, workload, err := renderIngestionWorker(k, c)
	if err != nil {
		return err
	}
	if err := retireChangedIngestion(ctx, cl, k, workload); err != nil {
		return err
	}
	if err := checkNamedAuditSpools(ctx, cl, k, c, workload.Name); err != nil {
		return err
	}
	for _, obj := range append(objects, workload) {
		if err := checkKnowledgeOwner(ctx, cl, obj, k); err != nil {
			return &knowledgeStatusError{reason: "OwnershipConflict", message: err.Error()}
		}
	}
	for _, obj := range append(objects, workload) {
		if err := r.Apply(ctx, cl, obj); err != nil {
			return err
		}
	}
	var live appsv1.StatefulSet
	if err := cl.Get(ctx, client.ObjectKeyFromObject(workload), &live); err != nil {
		return fmt.Errorf("ingestion: inspect worker readiness: %w", err)
	}
	ready := live.Status.ObservedGeneration == live.Generation && live.Status.UpdatedReplicas == 2 && live.Status.ReadyReplicas == 2 && live.Status.CurrentRevision == live.Status.UpdateRevision
	core.SetCondition(&k.Status.Conditions, k.Generation, "IngestionRuntimeReady", ready, "WorkerProgress", "current workers require a fresh completed inventory and drained source queues")
	return nil
}

// Named PVC checking shares the retrieval ownership/storage invariants.
func checkNamedAuditSpools(ctx context.Context, cl client.Client, k *api.AIKnowledgeBase, c KnowledgeRuntime, name string) error {
	for ordinal := range 2 {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metadata(k, fmt.Sprintf("audit-spool-%s-%d", name, ordinal))}
		if err := checkKnowledgeOwner(ctx, cl, pvc, k); err != nil {
			return &knowledgeStatusError{reason: "OwnershipConflict", message: err.Error()}
		}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(pvc), pvc); err == nil {
			if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != c.AuditStorageClass || !pvc.DeletionTimestamp.IsZero() {
				return &knowledgeStatusError{reason: "AuditStorageConflict", message: "retained audit volume requires an explicit storage migration"}
			}
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("ingestion: inspect audit volume: %w", err)
		}
	}
	return nil
}
