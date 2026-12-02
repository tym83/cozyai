package meteragent

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"testing"
	"time"
)

func TestWarmNodeTransitions(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "warm", UID: "node", CreationTimestamp: metav1.NewTime(at), Labels: map[string]string{api.LabelTenant: "tenant", LabelWarm: "true", LabelGPUClass: "h100"}}, Status: core.NodeStatus{Allocatable: core.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}, Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue, LastHeartbeatTime: metav1.NewTime(at)}}}}
	if err := a.ObserveNode(n, at); err != nil {
		t.Fatal(err)
	}
	n.Labels[LabelWarm] = "false"
	if err := a.ObserveNode(n, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if a.Spool.State.Records["node/0"].Interval.End == nil {
		t.Fatal("warm reservation continued on active node")
	}
	n.Labels[LabelWarm] = "true"
	if err := a.ObserveNode(n, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(a.Spool.State.Records) != 2 {
		t.Fatal(a.Spool.State)
	}
}
func TestVMIRunningLifetime(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	v := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "spec": map[string]any{"domain": map[string]any{"devices": map[string]any{"gpus": []any{map[string]any{"name": "gpu"}}}}}, "status": map[string]any{"phase": "Running", "phaseTransitionTimestamps": []any{map[string]any{"phase": "Running", "phaseTransitionTimestamp": at.Format(time.RFC3339Nano)}}}}}
	v.SetUID("vmi")
	v.SetName("gpu")
	v.SetLabels(map[string]string{api.LabelTenant: "tenant", api.LabelBillable: "true", LabelGPUClass: "h100"})
	v.SetCreationTimestamp(metav1.NewTime(at.Add(-time.Hour)))
	if err := a.ObserveVMI(v, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	iv := a.Spool.State.Records["vmi/0"].Interval
	if !iv.Start.Equal(at) || iv.GPUCount != 1 || iv.Product != usage.ProductVM {
		t.Fatal(iv)
	}
}
