package meteragent

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (a *Agent) ObserveNode(n *core.Node, now time.Time) error {
	if n.Labels[api.LabelTenant] != a.Tenant {
		return nil
	}
	ready := false
	var heartbeat time.Time
	for _, c := range n.Status.Conditions {
		if c.Type == core.NodeReady {
			ready = c.Status == core.ConditionTrue
			heartbeat = c.LastHeartbeatTime.Time
		}
	}
	var current *usage.IntervalUsage
	generation := -1
	for id, r := range a.Spool.State.Records {
		if r.Interval.ObjectUID != string(n.UID) || r.Interval.Product != usage.ProductWarmNode {
			continue
		}
		i, err := strconv.Atoi(strings.TrimPrefix(id, string(n.UID)+"/"))
		if err == nil && i > generation {
			generation = i
		}
		if r.Interval.End == nil {
			iv := r.Interval
			current = &iv
		}
	}
	active := n.Labels[LabelWarm] == "true" && ready && n.DeletionTimestamp == nil
	if current == nil && !active {
		return nil
	}
	if current == nil {
		iv := a.objectInterval(n.ObjectMeta, "Node", usage.ProductWarmNode, now)
		iv.IntervalID = fmt.Sprintf("%s/%d", n.UID, generation+1)
		if generation >= 0 {
			iv.Start = now
		}
		current = &iv
	}
	iv := *current
	iv.CheckpointAt = now
	iv.CapacityClass = usage.CapacityReserve
	gpu := n.Status.Allocatable[core.ResourceName("nvidia.com/gpu")]
	iv.GPUCount = int32(gpu.Value())
	if !active {
		end := now
		iv.EndSource = usage.EndObjectDeleted
		if !ready && !heartbeat.IsZero() {
			end = heartbeat
			iv.EndSource = usage.EndNodeLost
		}
		if n.DeletionTimestamp != nil {
			end = n.DeletionTimestamp.Time
		}
		iv.End = &end
	}
	return a.put(iv, now)
}
func (a *Agent) ObservePVC(v *core.PersistentVolumeClaim, now time.Time) error {
	if v.Labels[api.LabelBillable] != "true" || v.Labels[api.LabelTenant] != a.Tenant {
		return nil
	}
	iv := a.objectInterval(v.ObjectMeta, "PersistentVolumeClaim", usage.ProductVolume, now)
	q := v.Spec.Resources.Requests[core.ResourceStorage]
	iv.StorageBytes = q.Value()
	if v.Spec.StorageClassName != nil {
		iv.ResourceClass = *v.Spec.StorageClassName
	}
	return a.put(iv, now)
}
func (a *Agent) ObserveVMI(v *unstructured.Unstructured, now time.Time) error {
	if v.GetLabels()[api.LabelBillable] != "true" || v.GetLabels()[api.LabelTenant] != a.Tenant {
		return nil
	}
	phase, _, _ := unstructured.NestedString(v.Object, "status", "phase")
	if phase != "Running" && phase != "Succeeded" && phase != "Failed" {
		return nil
	}
	m := metav1.ObjectMeta{Name: v.GetName(), Namespace: v.GetNamespace(), UID: v.GetUID(), Labels: v.GetLabels(), CreationTimestamp: v.GetCreationTimestamp(), DeletionTimestamp: v.GetDeletionTimestamp()}
	iv := a.objectInterval(m, "VirtualMachineInstance", usage.ProductVM, now)
	gpus, _, _ := unstructured.NestedSlice(v.Object, "spec", "domain", "devices", "gpus")
	iv.GPUCount = int32(len(gpus))
	if iv.GPUCount == 0 {
		return nil
	}
	// Without a phase timestamp, the first Running observation is safer than
	// creation time, which includes scheduling and image loading.
	iv.Start = now
	transitions, _, _ := unstructured.NestedSlice(v.Object, "status", "phaseTransitionTimestamps")
	for _, x := range transitions {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		p, _ := m["phase"].(string)
		ts, _ := m["phaseTransitionTimestamp"].(string)
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		if p == "Running" {
			iv.Start = t
		}
		if p == "Succeeded" || p == "Failed" {
			iv.End = &t
			iv.EndSource = usage.EndObjectDeleted
		}
	}
	if (phase == "Succeeded" || phase == "Failed") && iv.End == nil {
		iv.End = &now
		iv.EndSource = usage.EndObjectDeleted
	}
	return a.put(iv, now)
}
