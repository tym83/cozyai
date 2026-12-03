package aisystem

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/enterprise"
	"reflect"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"time"
)

type InventoryReconciler struct {
	client.Client
	Pool *pgxpool.Pool
}

func (r *InventoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var s api.AISystem
	if err := r.Get(ctx, req.NamespacedName, &s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	inventory, err := enterprise.Discover(ctx, r.Client, s.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if r.Pool != nil {
		if err := enterprise.ObserveUsage(ctx, r.Pool, s.Namespace, time.Now().Add(-30*24*time.Hour), &inventory); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, v := range inventory.Systems {
		if v.Name == s.Name {
			before := s.DeepCopy()
			s.Status = v.Status
			s.Status.ObservedGeneration = s.Generation
			condition(&s.Status.Conditions, s.Generation, true, "Discovered", "tenant relationships refreshed")
			if !reflect.DeepEqual(before.Status, s.Status) {
				err = r.Status().Update(ctx, &s)
			}
			break
		}
	}
	return ctrl.Result{RequeueAfter: time.Minute}, err
}
