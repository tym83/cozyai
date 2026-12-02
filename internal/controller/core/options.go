// Package core defines the shared reconciler wiring contract. The controller
// implementation extends these options as its reconcilers land.
package core

import "github.com/tym83/cozyai/internal/workload"

type Options struct {
	Resolver            workload.ClusterResolver
	ControllerNamespace string
	ProviderNamespace   string
	Domain              string
	Images              Images
}
type Images struct{ Evaluation string }
