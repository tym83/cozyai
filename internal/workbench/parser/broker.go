package parser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
)

const requestUIDAnnotation = "ai.aenix.io/parser-request-uid"

// BrokerMode selects normal provisioning or withdrawal of every request.
type BrokerMode string

const (
	// BrokerActive provisions current, unexpired requests.
	BrokerActive BrokerMode = "active"
	// BrokerStopping revokes and cleans up every owned request.
	BrokerStopping BrokerMode = "stopping"
)

// Broker uses the controller's trusted AppCluster connection to provision two
// bounded staging requests. Worker-controlled objects never select permissions,
// service accounts, images, storage classes or another tenant's destination.
type Broker struct {
	Resolver             workload.ClusterResolver
	Config               Config
	WorkerServiceAccount string
}

// Sync processes the fixed request slots. Expired, deleted or stale-template
// requests retain their finalizer until the exact owned namespace is gone.
// A worker attempt lasts at most five minutes; requests expire after ten minutes.
func (b Broker) Sync(ctx context.Context, now time.Time, mode BrokerMode) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if b.Resolver == nil || now.IsZero() {
		return errors.New("invalid parser broker")
	}
	cluster, err := b.Resolver.Resolve(ctx, b.Config.Tenant)
	if err != nil {
		return fmt.Errorf("parser broker: resolve: %w", err)
	}
	if cluster == nil || cluster.Client == nil || cluster.Kind != workload.KindAppCluster || cluster.TenantNamespace != b.Config.Tenant {
		return errors.New("parser broker requires organization AppCluster")
	}
	var problems []error
	for _, name := range AccessRequestNames(b.Config.KnowledgeUID) {
		var request coordinationv1.Lease
		if err := cluster.Client.Get(ctx, client.ObjectKey{Namespace: b.Config.Tenant, Name: name}, &request); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			problems = append(problems, fmt.Errorf("parser broker: get request: %w", err))
			continue
		}
		if err := b.syncRequest(ctx, cluster.Client, &request, now, mode); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func (b Broker) requestConfig(request *coordinationv1.Lease) (Config, Plan, error) {
	c := b.Config
	if request.Spec.HolderIdentity == nil || request.UID == "" || request.Spec.LeaseDurationSeconds == nil || *request.Spec.LeaseDurationSeconds != ReservationSeconds {
		return c, Plan{}, errors.New("invalid parser broker request")
	}
	c.Attempt = *request.Spec.HolderIdentity
	c.Format = "md"
	c.InputSHA256 = strings.Repeat("0", 64)
	expected, err := AccessRequest(c, 0)
	if err != nil {
		return c, Plan{}, err
	}
	names := AccessRequestNames(c.KnowledgeUID)
	if request.Namespace != c.Tenant || (request.Name != names[0] && request.Name != names[1]) || request.Labels[api.LabelTenant] != c.Tenant || request.Labels[api.LabelManaged] != labelTrue || request.Labels[OwnerLabel] != expected.Labels[OwnerLabel] || request.Labels[AttemptLabel] != c.Attempt {
		return c, Plan{}, errors.New("parser request identity changed")
	}
	plan, err := Build(c)
	return c, plan, err
}

func (b Broker) syncRequest(ctx context.Context, cl client.Client, request *coordinationv1.Lease, now time.Time, mode BrokerMode) error {
	c, plan, err := b.requestConfig(request)
	if err != nil {
		return err
	}
	if request.CreationTimestamp.IsZero() || request.CreationTimestamp.After(now.Add(5*time.Second)) {
		return errors.New("parser request API creation time is invalid")
	}
	stale := request.Annotations[RequestTemplateAnnotation] != AccessTemplateDigest(c)
	expired := !now.Before(request.CreationTimestamp.Add(time.Duration(ReservationSeconds) * time.Second))
	if mode == BrokerStopping || stale || expired || !request.DeletionTimestamp.IsZero() {
		return b.cleanupRequest(ctx, cl, request, c, plan)
	}
	if !controllerutil.ContainsFinalizer(request, RequestFinalizer) {
		before := request.DeepCopy()
		controllerutil.AddFinalizer(request, RequestFinalizer)
		if err := cl.Patch(ctx, request, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("parser broker: protect request: %w", err)
		}
		return nil
	}
	return b.provision(ctx, cl, request, c, plan)
}

func (b Broker) provision(ctx context.Context, cl client.Client, request *coordinationv1.Lease, c Config, plan Plan) error {
	namespace, err := b.ensureNamespace(ctx, cl, request, plan)
	if err != nil {
		return err
	}
	if err := brokerNamespace(request, plan, namespace); err != nil {
		return err
	}
	if !namespace.DeletionTimestamp.IsZero() {
		return errors.New("parser namespace is terminating")
	}
	runner := Runner{Resolver: b.Resolver}
	if _, err := runner.Prepare(ctx, c); err != nil {
		return err
	}
	if err := ensureSession(ctx, cl, c, namespace.UID); err != nil {
		return err
	}
	grant := AccessGrant{Session: true, Client: cl, Config: c, NamespaceUID: namespace.UID, WorkerServiceAccount: b.WorkerServiceAccount}
	if err := grant.Grant(ctx); err != nil {
		return err
	}
	if err := grant.GrantInspection(ctx); err != nil {
		return errors.Join(err, grant.Revoke(ctx))
	}
	if request.Annotations[NamespaceUIDAnnotation] == string(namespace.UID) {
		return nil
	}
	before := request.DeepCopy()
	if request.Annotations == nil {
		request.Annotations = map[string]string{}
	}
	request.Annotations[NamespaceUIDAnnotation] = string(namespace.UID)
	if err := cl.Patch(ctx, request, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("parser broker: publish allocation: %w", err)
	}
	return nil
}

func (b Broker) ensureNamespace(ctx context.Context, cl client.Client, request *coordinationv1.Lease, plan Plan) (*corev1.Namespace, error) {
	var live corev1.Namespace
	err := cl.Get(ctx, client.ObjectKeyFromObject(plan.Namespace), &live)
	if err == nil {
		return &live, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("parser broker: get namespace: %w", err)
	}
	if request.Annotations[NamespaceUIDAnnotation] != "" {
		return nil, errors.New("allocated parser namespace disappeared")
	}
	desired := plan.Namespace.DeepCopy()
	desired.Annotations = map[string]string{requestUIDAnnotation: string(request.UID), "ai.aenix.io/durable-ingestion-attempt": labelTrue}
	if err := cl.Create(ctx, desired.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("parser broker: create namespace: %w", err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return nil, fmt.Errorf("parser broker: read namespace: %w", err)
	}
	return &live, nil
}

func brokerNamespace(request *coordinationv1.Lease, plan Plan, live *corev1.Namespace) error {
	expectedUID := request.Annotations[NamespaceUIDAnnotation]
	if live.UID == "" || live.ResourceVersion == "" || live.Annotations[requestUIDAnnotation] != string(request.UID) || live.Labels[OwnerLabel] != plan.Namespace.Labels[OwnerLabel] || live.Labels[api.LabelTenant] != request.Namespace || live.Labels[api.LabelManaged] != labelTrue || (expectedUID != "" && string(live.UID) != expectedUID) {
		return errors.New("parser namespace belongs to another request incarnation")
	}
	return nil
}

func (b Broker) cleanupRequest(ctx context.Context, cl client.Client, request *coordinationv1.Lease, c Config, plan Plan) error {
	if request.DeletionTimestamp.IsZero() {
		if err := cl.Delete(ctx, request, client.Preconditions{UID: &request.UID, ResourceVersion: &request.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("parser broker: expire request: %w", err)
		}
	}
	var namespace corev1.Namespace
	err := cl.Get(ctx, client.ObjectKeyFromObject(plan.Namespace), &namespace)
	if apierrors.IsNotFound(err) {
		return finishReservation(ctx, cl, request)
	}
	if err != nil {
		return fmt.Errorf("parser broker: inspect cleanup namespace: %w", err)
	}
	if err := brokerNamespace(request, plan, &namespace); err != nil {
		return err
	}
	if !namespace.DeletionTimestamp.IsZero() {
		return nil
	}
	grant := AccessGrant{Session: true, Client: cl, Config: c, NamespaceUID: namespace.UID, WorkerServiceAccount: b.WorkerServiceAccount}
	if err := grant.Revoke(ctx); err != nil {
		return err
	}
	if err := grant.RevokeInspection(ctx); err != nil {
		return err
	}
	if err := cl.Delete(ctx, &namespace, client.Preconditions{UID: &namespace.UID, ResourceVersion: &namespace.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("parser broker: delete namespace: %w", err)
	}
	return nil
}

func finishReservation(ctx context.Context, cl client.Client, request *coordinationv1.Lease) error {
	var live coordinationv1.Lease
	if err := cl.Get(ctx, client.ObjectKeyFromObject(request), &live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("parser broker: inspect request finalizer: %w", err)
	}
	if live.UID != request.UID {
		return errors.New("parser request slot was reused")
	}
	before := live.DeepCopy()
	controllerutil.RemoveFinalizer(&live, RequestFinalizer)
	if err := cl.Patch(ctx, &live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("parser broker: finish cleanup: %w", err)
	}
	return nil
}
