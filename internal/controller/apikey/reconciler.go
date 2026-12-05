// Package apikey projects declarative APIKey objects into the runtime key store.
package apikey

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"go.opentelemetry.io/otel"

	"github.com/google/uuid"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/workload"
)

type Reconciler struct {
	Client      client.Client
	Store       store.APIKeys
	Ring        *keymaterial.Keyring
	Resolver    workload.ClusterResolver
	ValidateKey func(context.Context, string, ai.APIKeySpec) error
}

func (r *Reconciler) SetupWithManager(m ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(m).For(&ai.APIKey{}).Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, span := otel.Tracer("cozyai").Start(ctx, "apikey.operation")
	defer span.End()
	var obj ai.APIKey
	if err := r.Client.Get(ctx, req.NamespacedName, &obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !obj.DeletionTimestamp.IsZero() {
		if slices.Contains(obj.Finalizers, ai.FinalizerAPIKey) {
			rows, err := r.Store.ListByTenant(ctx, obj.Namespace)
			if err != nil {
				return ctrl.Result{}, err
			}
			ref := obj.Namespace + "/" + obj.Name + "/" + string(obj.UID)
			for _, k := range rows {
				if k.K8sRef == ref {
					if err = r.Store.Revoke(ctx, k.ID, time.Now().UTC()); err != nil {
						return ctrl.Result{}, err
					}
				}
			}
			obj.Finalizers = slices.DeleteFunc(obj.Finalizers, func(s string) bool { return s == ai.FinalizerAPIKey })
			return ctrl.Result{}, r.Client.Update(ctx, &obj)
		}
		return ctrl.Result{}, nil
	}
	if !slices.Contains(obj.Finalizers, ai.FinalizerAPIKey) {
		obj.Finalizers = append(obj.Finalizers, ai.FinalizerAPIKey)
		if err := r.Client.Update(ctx, &obj); err != nil {
			return ctrl.Result{}, err
		}
	}
	s := obj.Spec
	if r.ValidateKey != nil && (s.ExpiresAt == nil || s.ExpiresAt.After(time.Now())) {
		if err := r.ValidateKey(ctx, obj.Namespace, s); err != nil {
			if revokeErr := r.revokeDeniedKey(ctx, obj.Status.KeyID); revokeErr != nil {
				return ctrl.Result{}, revokeErr
			}
			obj.Status.Phase = ai.APIKeyFailed
			obj.Status.ObservedGeneration = obj.Generation
			meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: ai.ConditionSynced, Status: metav1.ConditionFalse, Reason: "OrganizationPolicyDenied", Message: "Key does not satisfy organization policy", ObservedGeneration: obj.Generation})
			return ctrl.Result{RequeueAfter: 2 * time.Second}, r.Client.Status().Update(ctx, &obj)
		}
	}
	cl := r.Client
	namespace := obj.Namespace
	name, key := "", ""
	generated := s.SecretTarget != nil
	if generated {
		t := s.SecretTarget
		name, key = t.Name, t.Key
		if key == "" {
			key = "OPENAI_API_KEY"
		}
		if t.Namespace != "" {
			namespace = t.Namespace
		}
		if t.Cluster == "workload" {
			if r.Resolver == nil {
				return ctrl.Result{}, fmt.Errorf("workload resolver unavailable")
			}
			remote, err := r.Resolver.Resolve(ctx, obj.Namespace)
			if err != nil {
				return ctrl.Result{}, err
			}
			cl = remote.Client
		} else if namespace != obj.Namespace {
			return ctrl.Result{}, fmt.Errorf("management target must be in APIKey namespace")
		}
	} else if s.ExternalSecretRef != nil {
		name, key = s.ExternalSecretRef.Name, s.ExternalSecretRef.Key
	} else {
		return ctrl.Result{}, fmt.Errorf("key material source is required")
	}
	var secret core.Secret
	err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &secret)
	material := ""
	if err == nil {
		material = string(secret.Data[key])
		if generated && secret.Annotations["ai.aenix.io/apikey-uid"] != string(obj.UID) {
			return ctrl.Result{}, fmt.Errorf("target secret belongs to another resource")
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if material == "" {
		if !generated {
			if obj.Status.KeyID != "" {
				if err := r.Store.Revoke(ctx, obj.Status.KeyID, time.Now().UTC()); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, fmt.Errorf("external key material unavailable")
		}
		if obj.Status.KeyID != "" {
			if err := r.Store.Revoke(ctx, obj.Status.KeyID, time.Now().UTC()); err != nil {
				return ctrl.Result{}, err
			}
		}
		material, _, err = keymaterial.Generate()
		if err != nil {
			return ctrl.Result{}, err
		}
		if secret.Name == "" {
			secret = core.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: map[string]string{"ai.aenix.io/apikey-uid": string(obj.UID)}}, Data: map[string][]byte{key: []byte(material)}}
			if err = cl.Create(ctx, &secret); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			if secret.Data == nil {
				secret.Data = map[string][]byte{}
			}
			secret.Data[key] = []byte(material)
			if err = cl.Update(ctx, &secret); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	// The Secret is written first, so a retry after a crash recovers the same
	// material rather than issuing an undisclosed second key.
	hash := r.Ring.Sum(r.Ring.Current(), material)
	id := obj.Status.KeyID
	if id == "" {
		id = uuid.NewString()
	}
	now := time.Now().UTC()
	k := store.APIKey{ID: id, Prefix: keymaterial.DisplayPrefix(material, hash), HMAC: hash, HMACKeyID: r.Ring.Current(), Name: obj.Name, OwnerKind: s.Owner.Kind, Owner: s.Owner.Name, Tenant: obj.Namespace, Project: s.Project, Component: s.Component, AISystem: s.AISystem, AgentPolicy: s.AgentPolicy, AllowedModels: s.AllowedModels, RPMLimit: s.Limits.RequestsPerMinute, TPMLimit: s.Limits.TokensPerMinute, MaxConcurrency: s.Limits.MaxConcurrency, Source: store.KeySourceGitOps, K8sRef: obj.Namespace + "/" + obj.Name + "/" + string(obj.UID), CreatedAt: now, UpdatedAt: now}
	if k.OwnerKind == "" {
		k.OwnerKind = "service"
	}
	if s.ExpiresAt != nil {
		k.ExpiresAt = &s.ExpiresAt.Time
	}
	if s.Budget != nil {
		b := store.Decimal(s.Budget.Amount)
		k.Budget = &b
		k.BudgetPeriod = string(s.Budget.Period)
	}
	for _, cidr := range s.AllowedCIDRs {
		p, e := netip.ParsePrefix(cidr)
		if e != nil {
			return ctrl.Result{}, e
		}
		k.AllowedCIDRs = append(k.AllowedCIDRs, p)
	}
	if err = r.Store.UpsertGitOps(ctx, k); err != nil {
		return ctrl.Result{}, err
	}
	stored, err := r.Store.GetByHMAC(ctx, hash)
	if err != nil {
		return ctrl.Result{}, err
	}
	obj.Status.KeyID = stored.ID
	obj.Status.Prefix = k.Prefix
	obj.Status.Phase = ai.APIKeyActive
	if !k.Usable(now) {
		obj.Status.Phase = ai.APIKeyExpired
	}
	obj.Status.ObservedGeneration = obj.Generation
	meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: ai.ConditionSynced, Status: metav1.ConditionTrue, Reason: "Projected", Message: "Key hash and metadata are synchronized", ObservedGeneration: obj.Generation})
	if generated {
		meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: ai.ConditionSecretWritten, Status: metav1.ConditionTrue, Reason: "MaterialStored", Message: "Material is present in the target Secret", ObservedGeneration: obj.Generation})
	}
	return ctrl.Result{RequeueAfter: 2 * time.Second}, r.Client.Status().Update(ctx, &obj)
}

func (r *Reconciler) revokeDeniedKey(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if err := r.Store.Revoke(ctx, id, time.Now().UTC()); err != nil {
		return fmt.Errorf("revoke policy-denied key: %w", err)
	}
	return nil
}
