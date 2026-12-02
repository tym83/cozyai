package aisystem

import (
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	ctrl "sigs.k8s.io/controller-runtime"
)

// Setup uses the leader-elected controller manager and the shared workload resolver.
func Setup(mgr ctrl.Manager, opts core.Options) error {
	if opts.Resolver == nil {
		return fmt.Errorf("aisystem: workload resolver is required")
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("aisystem-inventory").For(&api.AISystem{}).Complete(&InventoryReconciler{Client: mgr.GetClient(), Pool: opts.InventoryPool}); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("evaluation").For(&api.Evaluation{}).Complete(&EvaluationReconciler{Client: mgr.GetClient(), Resolver: opts.Resolver, Image: opts.Images.Evaluation, RedTeamImage: opts.Images.RedTeam}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("evaluation-schedule").For(&api.EvaluationSchedule{}).Complete(&ScheduleReconciler{Client: mgr.GetClient()})
}
