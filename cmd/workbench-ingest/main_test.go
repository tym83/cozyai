package main

import (
	"testing"

	"github.com/tym83/cozyai/internal/workload"
)

func TestLocalResolverRejectsForeignTenantAndCluster(t *testing.T) {
	r := localAppCluster{cluster: &workload.Cluster{Kind: workload.KindAppCluster, TenantNamespace: "tenant-bank"}}
	if _, err := r.Resolve(t.Context(), "tenant-bank"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(t.Context(), "other"); err == nil {
		t.Fatal("foreign tenant accepted")
	}
	r.cluster.Kind = workload.KindComputePlane
	if _, err := r.Resolve(t.Context(), "tenant-bank"); err == nil {
		t.Fatal("compute plane accepted")
	}
}
