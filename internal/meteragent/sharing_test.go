package meteragent

import (
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"testing"
	"time"
)

func TestSharedResourcesAreMeteredAsAllocatedUnits(t *testing.T) {
	for _, rn := range []core.ResourceName{"nvidia.com/gpu", "nvidia.com/mig-1g.10gb", "nvidia.com/gpu.shared"} {
		t.Run(string(rn), func(t *testing.T) {
			a, s := newAgent(t)
			at := time.Now().UTC()
			p := pod(at)
			p.Labels[LabelGPUClass] = "shared-class"
			p.Spec.Containers = []core.Container{{Name: "main", Resources: core.ResourceRequirements{Limits: core.ResourceList{rn: resource.MustParse("1"), "rdma/rdma_shared_device_a": resource.MustParse("1")}}}}
			if _, err := a.ObservePod(p, nil, at); err != nil {
				t.Fatal(err)
			}
			if err := a.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(s.states) != 1 {
				t.Fatal(s.states)
			}
			for _, iv := range s.states {
				if iv.GPUCount != 1 || iv.GPUClass != "shared-class" {
					t.Fatal(iv)
				}
			}
		})
	}
}
