package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

const (
	// RequestTemplateAnnotation binds a request to provider-owned parser settings.
	RequestTemplateAnnotation = "ai.aenix.io/parser-template"
	// NamespaceUIDAnnotation is written by the controller after scoped access exists.
	NamespaceUIDAnnotation = "ai.aenix.io/parser-namespace-uid"
	// RequestFinalizer keeps a request until its private namespace is gone.
	RequestFinalizer = "ai.aenix.io/parser-reservation"
	// ReservationSeconds bounds abandoned requests without trusting client clocks.
	ReservationSeconds int32 = 600
)

// AccessRequestNames returns the two bounded request slots for a knowledge UID.
func AccessRequestNames(knowledgeUID string) []string {
	sum := sha256.Sum256([]byte(knowledgeUID))
	prefix := "kb-" + hex.EncodeToString(sum[:12]) + "-parse-"
	return []string{prefix + "0", prefix + "1"}
}

// AccessTemplateDigest excludes document identity/content and the attempt nonce.
func AccessTemplateDigest(c Config) string {
	c.Attempt = ""
	c.Format = ""
	c.InputSHA256 = ""
	encoded, _ := json.Marshal(struct {
		Version string
		Config  Config
	}{Version: "session-v1", Config: c})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// AccessRequest builds a bounded metadata-only request. The controller derives
// all permissions from its provider configuration, never from request fields.
func AccessRequest(c Config, slot int) (*coordinationv1.Lease, error) {
	plan, err := Build(c)
	if err != nil || uuid.Validate(c.Attempt) != nil || slot < 0 || slot > 1 {
		return nil, errors.New("invalid parser reservation")
	}
	labels := map[string]string{api.LabelManaged: labelTrue, api.LabelTenant: c.Tenant, OwnerLabel: plan.Namespace.Labels[OwnerLabel], AttemptLabel: c.Attempt}
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: AccessRequestNames(c.KnowledgeUID)[slot], Namespace: c.Tenant, Labels: labels, Annotations: map[string]string{RequestTemplateAnnotation: AccessTemplateDigest(c)}}, Spec: coordinationv1.LeaseSpec{HolderIdentity: new(c.Attempt), LeaseDurationSeconds: new(ReservationSeconds)}}, nil
}

// NamespaceReservations is the worker-side boundary for trusted provisioning.
type NamespaceReservations interface {
	Reserve(context.Context, Config) (*Reservation, error)
}

// LeaseAccess requests scoped access through fixed organization-local Lease slots.
// It never creates namespaces, isolation resources, Roles or RoleBindings.
type LeaseAccess struct{ Client client.Client }

// Reservation tracks one API Lease incarnation. Release cannot delete a new
// request that reused the same slot, even after cancellation or worker restart.
type Reservation struct {
	Namespace *corev1.Namespace
	request   client.ObjectKey
	uid       types.UID
	client    client.Client
}

// Reserve waits for controller provisioning and verifies the returned namespace
// UID. Callers must bound the context; no request supplies its own permissions.
func (a LeaseAccess) Reserve(ctx context.Context, c Config) (reservation *Reservation, err error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if a.Client == nil {
		return nil, errors.New("parser reservation client is unavailable")
	}
	request, err := a.claim(ctx, c)
	if err != nil {
		return nil, err
	}
	reservation = &Reservation{request: client.ObjectKeyFromObject(request), uid: request.UID, client: a.Client}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
			defer cancel()
			err = errors.Join(err, reservation.Release(cleanup))
			reservation = nil
		}
	}()
	err = waitAccess(ctx, func() (bool, error) { return reservation.ready(ctx, c) })
	if err != nil {
		return reservation, err
	}
	return reservation, nil
}

func (a LeaseAccess) claim(ctx context.Context, c Config) (*coordinationv1.Lease, error) {
	for slot := range 2 {
		desired, err := AccessRequest(c, slot)
		if err != nil {
			return nil, err
		}
		created := desired.DeepCopy()
		if err := a.Client.Create(ctx, created); err != nil {
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			return nil, fmt.Errorf("parser reservation: create request: %w", err)
		}
		if created.UID == "" {
			return nil, errors.New("parser request has no API UID")
		}
		desired.UID = created.UID
		return desired, nil
	}
	return nil, errors.New("parser reservation slots are occupied")
}

func (r *Reservation) ready(ctx context.Context, c Config) (bool, error) {
	var request coordinationv1.Lease
	if err := r.client.Get(ctx, r.request, &request); err != nil {
		return false, fmt.Errorf("parser reservation: get request: %w", err)
	}
	if request.UID != r.uid || !request.DeletionTimestamp.IsZero() || request.Spec.HolderIdentity == nil || *request.Spec.HolderIdentity != c.Attempt || request.Spec.LeaseDurationSeconds == nil || *request.Spec.LeaseDurationSeconds != ReservationSeconds || request.Annotations[RequestTemplateAnnotation] != AccessTemplateDigest(c) {
		return false, errors.New("parser reservation changed")
	}
	namespaceUID := request.Annotations[NamespaceUIDAnnotation]
	if namespaceUID == "" {
		return false, nil
	}
	if !slices.Contains(request.Finalizers, RequestFinalizer) {
		return false, errors.New("parser reservation cleanup is not protected")
	}
	plan, err := Build(c)
	if err != nil {
		return false, err
	}
	var live corev1.Namespace
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(plan.Namespace), &live); err != nil {
		return false, fmt.Errorf("parser reservation: get namespace: %w", err)
	}
	if live.UID != types.UID(namespaceUID) || !live.DeletionTimestamp.IsZero() || live.Labels[OwnerLabel] != plan.Namespace.Labels[OwnerLabel] || live.Labels[api.LabelTenant] != c.Tenant || live.Labels[AttemptLabel] != c.Attempt || live.Labels[api.LabelManaged] != labelTrue || live.Labels["pod-security.kubernetes.io/enforce"] != restrictedPolicy {
		return false, errors.New("parser reservation namespace changed")
	}
	r.Namespace = live.DeepCopy()
	return true, nil
}

// Release deletes only this request incarnation and waits for controller cleanup.
// The controller removes its finalizer only after namespace deletion completes.
func (r *Reservation) Release(ctx context.Context) error {
	if r == nil || r.client == nil || r.uid == "" {
		return errors.New("invalid parser reservation handle")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return waitAccess(ctx, func() (bool, error) {
		var live coordinationv1.Lease
		if err := r.client.Get(ctx, r.request, &live); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("parser reservation: read cleanup state: %w", err)
		}
		if live.UID != r.uid {
			return true, nil
		}
		if !live.DeletionTimestamp.IsZero() {
			return false, nil
		}
		if err := r.client.Delete(ctx, &live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, fmt.Errorf("parser reservation: request cleanup: %w", err)
		}
		return false, nil
	})
}

func waitAccess(ctx context.Context, check func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("parser reservation: deadline: %w", err)
		}
		ready, err := check()
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("parser reservation: wait: %w", ctx.Err())
		case <-timer.C:
		}
	}
}
