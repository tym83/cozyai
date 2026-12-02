package meteragent

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
	core "k8s.io/api/core/v1"
)

const (
	LabelGPUClass    = "ai.aenix.io/gpu-class"
	LabelCapacity    = "ai.aenix.io/capacity-class"
	LabelBillingMode = "ai.aenix.io/billing-mode"
	LabelWarm        = "ai.aenix.io/warm"
)

type Batch struct {
	Intervals []usage.IntervalUsage  `json:"intervals"`
	Lifecycle []store.LifecycleEvent `json:"lifecycle,omitempty"`
}
type Sender interface {
	Send(context.Context, Batch) ([]string, error)
}
type Agent struct {
	Spool            *Spool
	Sender           Sender
	Cluster          string
	Tenant           string
	Checkpoint       time.Duration
	FinalizerTimeout time.Duration
	BillPull         bool
}

func Key(iv usage.IntervalUsage) string { return fmt.Sprintf("%s#%d", iv.IntervalID, iv.Sequence) }
func (a *Agent) Flush(ctx context.Context) error {
	if a.Spool.Failed != nil {
		return a.Spool.Failed
	}
	count := len(a.Spool.State.Lifecycle)
	if count > 1000 {
		count = 1000
	}
	batch := Batch{Lifecycle: a.Spool.State.Lifecycle[:count]}
	ids := make([]string, 0, len(a.Spool.State.Records))
	for id := range a.Spool.State.Records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		r := a.Spool.State.Records[id]
		if r.Acked < r.Interval.Sequence {
			batch.Intervals = append(batch.Intervals, r.Interval)
			if len(batch.Intervals) == 1000 {
				break
			}
		}
	}
	if len(batch.Intervals) == 0 && len(batch.Lifecycle) == 0 {
		return nil
	}
	ack, err := a.Sender.Send(ctx, batch)
	if err != nil {
		return err
	}
	for id, r := range a.Spool.State.Records {
		if slices.Contains(ack, Key(r.Interval)) {
			r.Acked = r.Interval.Sequence
			r.PendingSince = time.Time{}
			a.Spool.State.Records[id] = r
		}
	}
	a.Spool.State.Lifecycle = a.Spool.State.Lifecycle[count:]
	return a.Spool.Save()
}
func (a *Agent) put(iv usage.IntervalUsage, now time.Time) error {
	r, ok := a.Spool.State.Records[iv.IntervalID]
	if ok && r.Interval.End != nil {
		return nil
	}
	checkpoint := a.Checkpoint
	if checkpoint <= 0 {
		checkpoint = time.Minute
	}
	if ok && iv.End == nil && iv.CheckpointAt.Sub(r.Interval.CheckpointAt) < checkpoint {
		return nil
	}
	if ok {
		iv.Start = r.Interval.Start
		iv.Sequence = r.Interval.Sequence + 1
	} else {
		iv.Sequence = 1
	}
	if iv.End != nil && iv.End.Before(iv.Start) {
		t := iv.Start
		iv.End = &t
	}
	if iv.CheckpointAt.Before(iv.Start) {
		iv.CheckpointAt = iv.Start
	}
	if r.PendingSince.IsZero() {
		r.PendingSince = now
	}
	r.Interval = iv
	a.Spool.State.Records[iv.IntervalID] = r
	return a.Spool.Save()
}
func earlier(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// ObservePod returns true only when all closing states are acknowledged or the
// durable safety-valve record has been written. The caller owns finalizer patches.
func (a *Agent) ObservePod(p *core.Pod, heartbeat *time.Time, now time.Time) (bool, error) {
	if a.Spool.Failed != nil {
		return false, a.Spool.Failed
	}
	if p.Labels[api.LabelManaged] != "true" || p.Labels[api.LabelBillable] != "true" {
		return false, nil
	}
	if p.Labels[api.LabelTenant] != a.Tenant {
		return false, fmt.Errorf("unexpected tenant on pod %s", p.Name)
	}
	// Node billing and per-pod GPU billing are mutually exclusive.
	if excludedPod(p) {
		return true, nil
	}
	var start, finish, restartedAt time.Time
	allStopped := true
	var restart int32
	statuses := append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...)
	for _, c := range statuses {
		if c.RestartCount > restart {
			restart = c.RestartCount
		}
		if c.State.Running != nil {
			allStopped = false
			start = earlier(start, c.State.Running.StartedAt.Time)
			if c.RestartCount > 0 {
				restartedAt = later(restartedAt, c.State.Running.StartedAt.Time)
			}
		}
		if c.State.Waiting != nil {
			allStopped = false
		}
		if c.State.Terminated != nil {
			start = earlier(start, c.State.Terminated.StartedAt.Time)
			finish = later(finish, c.State.Terminated.FinishedAt.Time)
		}
		if c.LastTerminationState.Terminated != nil && start.IsZero() {
			start = earlier(start, c.LastTerminationState.Terminated.StartedAt.Time)
		}
	}
	if a.BillPull && p.Status.StartTime != nil {
		start = p.Status.StartTime.Time
	}
	product := usage.Product(p.Labels[api.LabelProduct])
	issued := time.Time{}
	if product == usage.ProductSandbox {
		var err error
		issued, err = time.Parse(time.RFC3339Nano, p.Annotations["ai.aenix.io/issued-at"])
		if err != nil {
			return false, fmt.Errorf("sandbox %s requires issued-at timestamp", p.Name)
		}
		start = issued
	}
	id := usage.PodIntervalID(string(p.UID), restart)
	if product == usage.ProductSandboxWarm {
		id += "/warm"
	}
	previous := time.Time{}
	for key, r := range a.Spool.State.Records {
		if strings.HasPrefix(key, string(p.UID)+"/") && key != id && r.Interval.End == nil {
			end := restartedAt
			if !issued.IsZero() {
				end = issued
			}
			if end.IsZero() {
				end = now
			}
			if end.IsZero() {
				end = now
			}
			iv := r.Interval
			iv.End = &end
			iv.EndSource = usage.EndContainerTerminated
			iv.CheckpointAt = end
			if err := a.put(iv, now); err != nil {
				return false, err
			}
			previous = end
		}
	}
	if start.IsZero() {
		if r, ok := a.Spool.State.Records[id]; ok {
			start = r.Interval.Start
		} else {
			return p.DeletionTimestamp != nil, nil
		}
	}
	if !previous.IsZero() {
		start = previous
	}
	iv := usage.IntervalUsage{IntervalID: id, Product: usage.Product(p.Labels[api.LabelProduct]), Attribution: usage.Attribution{Tenant: a.Tenant, Org: p.Labels["aep.aenix.io/organization"], Tier: p.Labels["aep.aenix.io/tier"], Project: p.Labels["aep.aenix.io/project"], Component: p.Labels["aep.aenix.io/component"], AISystem: p.Labels[api.LabelAISystem]}, WorkloadCluster: a.Cluster, Namespace: p.Namespace, ObjectKind: "Pod", ObjectName: p.Name, ObjectUID: string(p.UID), GPUClass: p.Labels[LabelGPUClass], CapacityClass: usage.CapacityClass(p.Labels[LabelCapacity]), TemplateID: p.Labels[api.LabelTemplateID], TemplateVersion: p.Labels[api.LabelTemplateVersion], Start: start.UTC().Truncate(time.Millisecond), CheckpointAt: now.UTC().Truncate(time.Millisecond), Billable: true}
	// Keep the pod UID as the interval identity while attributing inference
	// capacity to the management endpoint, rather than its ephemeral pod name.
	if iv.Product == usage.ProductInferenceEndpoint && p.Labels[api.LabelEndpoint] != "" {
		iv.ObjectKind = "InferenceEndpoint"
		iv.ObjectName = p.Labels[api.LabelEndpoint]
	}
	if iv.CapacityClass == "" {
		iv.CapacityClass = usage.CapacityOnDemand
	}
	if iv.Product == usage.ProductSandboxWarm {
		iv.CapacityClass = usage.CapacityReserve
	}
	for _, c := range p.Spec.Containers {
		for name, quantity := range c.Resources.Limits {
			if name == "nvidia.com/gpu" || name == "nvidia.com/gpu.shared" || strings.HasPrefix(string(name), "nvidia.com/mig-") {
				iv.GPUCount += int32(quantity.Value())
			}
		}
		iv.CPUMillis += c.Resources.Requests.Cpu().MilliValue()
		iv.MemoryBytes += c.Resources.Requests.Memory().Value()
	}
	switch {
	case heartbeat != nil:
		t := heartbeat.UTC().Truncate(time.Millisecond)
		iv.End = &t
		iv.EndSource = usage.EndNodeLost
	case p.Status.Phase == core.PodSucceeded || p.Status.Phase == core.PodFailed:
		if finish.IsZero() {
			finish = now
		}
		iv.End = &finish
		iv.EndSource = usage.EndContainerTerminated
	case p.DeletionTimestamp != nil:
		end := p.DeletionTimestamp.Time
		if allStopped && !finish.IsZero() && finish.Before(end) {
			end = finish
		}
		iv.End = &end
		iv.EndSource = usage.EndPodDeleted
	}
	if err := a.put(iv, now); err != nil {
		return false, err
	}
	if p.DeletionTimestamp == nil {
		return false, nil
	}
	removable := true
	for key, r := range a.Spool.State.Records {
		if !strings.HasPrefix(key, string(p.UID)+"/") {
			continue
		}
		if r.Acked >= r.Interval.Sequence && r.Interval.End != nil {
			continue
		}
		timeout := a.FinalizerTimeout
		if timeout <= 0 {
			timeout = 10 * time.Minute
		}
		if !r.PendingSince.IsZero() && now.Sub(r.PendingSince) >= timeout {
			if r.Interval.EndSource == usage.EndReconciledLater {
				continue
			}
			r.Interval.EndSource = usage.EndReconciledLater
			r.Interval.Sequence++
			a.Spool.State.Records[key] = r
			a.Spool.State.SafetyReleases++
		} else {
			removable = false
		}
	}
	if err := a.Spool.Save(); err != nil {
		return false, err
	}
	return removable, nil
}

// The VMI owns GPU billing for its launcher pod. Charging both representations
// would duplicate the same allocated devices even if both are labelled billable.
func excludedPod(p *core.Pod) bool {
	if p.Labels[LabelBillingMode] == "node" {
		return true
	}
	for _, owner := range p.OwnerReferences {
		if owner.Kind == "VirtualMachineInstance" && strings.HasPrefix(owner.APIVersion, "kubevirt.io/") {
			return true
		}
	}
	return p.Labels["kubevirt.io"] == "virt-launcher"
}
