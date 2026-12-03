package meteragent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type sink struct {
	fail   bool
	states map[string]usage.IntervalUsage
}

func (s *sink) Send(_ context.Context, b Batch) ([]string, error) {
	if s.fail {
		return nil, errors.New("meter unavailable")
	}
	var ack []string
	for _, iv := range b.Intervals {
		if old, ok := s.states[iv.IntervalID]; !ok || old.Sequence < iv.Sequence {
			s.states[iv.IntervalID] = iv
		}
		ack = append(ack, Key(iv))
	}
	return ack, nil
}
func pod(at time.Time) *core.Pod {
	return &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "gpu", Namespace: "work", UID: "pod-uid", Labels: map[string]string{api.LabelManaged: "true", api.LabelBillable: "true", api.LabelTenant: "tenant", api.LabelProduct: "gpu-pod"}}, Status: core.PodStatus{Phase: core.PodRunning, ContainerStatuses: []core.ContainerStatus{{Name: "main", State: core.ContainerState{Running: &core.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}}}}}
}
func newAgent(t *testing.T) (*Agent, *sink) {
	t.Helper()
	spool, err := Open(filepath.Join(t.TempDir(), "spool.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &sink{states: map[string]usage.IntervalUsage{}}
	return &Agent{Spool: spool, Sender: s, Cluster: "cluster", Tenant: "tenant", Checkpoint: time.Second}, s
}
func TestOutageDeletionAndAgentRestart(t *testing.T) {
	a, s := newAgent(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at)
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	s.fail = true
	end := at.Add(3 * time.Minute)
	p.DeletionTimestamp = &metav1.Time{Time: end}
	remove, err := a.ObservePod(p, nil, end)
	if err != nil || remove {
		t.Fatalf("premature release: %v %v", remove, err)
	}
	if err = a.Flush(ctx); err == nil {
		t.Fatal("expected outage")
	}
	a.Spool, err = Open(a.Spool.Path)
	if err != nil {
		t.Fatal(err)
	}
	s.fail = false
	if err = a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	remove, err = a.ObservePod(p, nil, end.Add(time.Second))
	if err != nil || !remove {
		t.Fatalf("ack did not release: %v %v", remove, err)
	}
	if len(s.states) != 1 || !s.states["pod-uid/0"].End.Equal(end) {
		t.Fatal(s.states)
	}
}
func TestSafetyValve(t *testing.T) {
	a, s := newAgent(t)
	s.fail = true
	at := time.Now()
	p := pod(at)
	p.DeletionTimestamp = &metav1.Time{Time: at.Add(time.Second)}
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	remove, err := a.ObservePod(p, nil, at.Add(11*time.Minute))
	if err != nil || !remove {
		t.Fatalf("%v %v", remove, err)
	}
	r := a.Spool.State.Records["pod-uid/0"]
	if r.Interval.EndSource != "reconciled-later" || a.Spool.State.SafetyReleases != 1 {
		t.Fatal(r)
	}
}
func TestNodeLossAndClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{0, -2 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			a, _ := newAgent(t)
			at := time.Now().UTC().Truncate(time.Millisecond)
			p := pod(at)
			hb := at.Add(skew)
			if _, err := a.ObservePod(p, &hb, at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			r := a.Spool.State.Records["pod-uid/0"]
			expected := hb
			if hb.Before(at) {
				expected = at
			}
			if !r.Interval.End.Equal(expected) || r.Interval.EndSource != usage.EndNodeLost {
				t.Fatal(r)
			}
		})
	}
}
func TestRestartIntervalsDoNotOverlap(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at)
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	p.Status.ContainerStatuses[0].RestartCount = 1
	p.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(at.Add(time.Minute))
	if _, err := a.ObservePod(p, nil, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	old, next := a.Spool.State.Records["pod-uid/0"], a.Spool.State.Records["pod-uid/1"]
	if old.Interval.End == nil || !old.Interval.End.Equal(next.Interval.Start) {
		t.Fatal(old, next)
	}
}
func TestNodeBillingExcludesPod(t *testing.T) {
	a, _ := newAgent(t)
	p := pod(time.Now())
	p.Labels[LabelBillingMode] = "node"
	if _, err := a.ObservePod(p, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(a.Spool.State.Records) != 0 {
		t.Fatal("double billing")
	}
}

func TestCompletedInitContainerDoesNotShortenDeletion(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at.Add(time.Second))
	p.Status.InitContainerStatuses = []core.ContainerStatus{{Name: "init", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{StartedAt: metav1.NewTime(at), FinishedAt: metav1.NewTime(at.Add(time.Second))}}}}
	end := at.Add(time.Hour)
	p.DeletionTimestamp = &metav1.Time{Time: end}
	if _, err := a.ObservePod(p, nil, end); err != nil {
		t.Fatal(err)
	}
	got := a.Spool.State.Records["pod-uid/0"].Interval
	if got.End == nil || !got.End.Equal(end) {
		t.Fatalf("init termination shortened interval: %+v", got)
	}
}
func TestRestartWithInitPreservesBoundary(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at.Add(time.Second))
	p.Status.InitContainerStatuses = []core.ContainerStatus{{Name: "init", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{StartedAt: metav1.NewTime(at), FinishedAt: metav1.NewTime(at.Add(time.Second))}}}}
	if _, err := a.ObservePod(p, nil, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	p.Status.ContainerStatuses[0].RestartCount = 1
	boundary := at.Add(time.Minute)
	p.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(boundary)
	if _, err := a.ObservePod(p, nil, boundary); err != nil {
		t.Fatal(err)
	}
	if got := a.Spool.State.Records["pod-uid/0"].Interval.End; got == nil || !got.Equal(boundary) {
		t.Fatal(got)
	}
}

func TestSandboxWarmToClaim(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at)
	p.Labels[api.LabelProduct] = string(usage.ProductSandboxWarm)
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	issued := at.Add(2 * time.Minute)
	p.Labels[api.LabelProduct] = string(usage.ProductSandbox)
	p.Annotations = map[string]string{"ai.aenix.io/issued-at": issued.Format(time.RFC3339Nano)}
	if _, err := a.ObservePod(p, nil, issued.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	warm := a.Spool.State.Records["pod-uid/0/warm"].Interval
	active := a.Spool.State.Records["pod-uid/0"].Interval
	if warm.End == nil || !warm.End.Equal(issued) || !active.Start.Equal(issued) || active.Product != usage.ProductSandbox {
		t.Fatal(warm, active)
	}
}

func TestSpoolFailurePreventsRelease(t *testing.T) {
	a, _ := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at)
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	a.Spool.Path = t.TempDir()
	end := at.Add(time.Second)
	p.DeletionTimestamp = &metav1.Time{Time: end}
	if remove, err := a.ObservePod(p, nil, end); err == nil || remove {
		t.Fatalf("failed write allowed release: %v %v", remove, err)
	}
	if remove, err := a.ObservePod(p, nil, end.Add(time.Hour)); err == nil || remove {
		t.Fatalf("failed spool did not fail closed: %v %v", remove, err)
	}
}

func TestVMILauncherIsNotDoubleBilled(t *testing.T) {
	a, _ := newAgent(t)
	p := pod(time.Now())
	p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachineInstance", Name: "vm", UID: "vm"}}
	if _, err := a.ObservePod(p, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(a.Spool.State.Records) != 0 {
		t.Fatal("VMI launcher duplicated GPU usage")
	}
}

func TestEnterpriseAttribution(t *testing.T) {
	a, s := newAgent(t)
	at := time.Now().UTC().Truncate(time.Millisecond)
	p := pod(at)
	p.Labels[api.LabelProduct] = string(usage.ProductInferenceEndpoint)
	p.Labels[api.LabelEndpoint] = "credit-model"
	p.Labels[api.LabelAISystem] = "credit"
	p.Labels["aep.aenix.io/project"] = "risk"
	if _, err := a.ObservePod(p, nil, at); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	iv := s.states["pod-uid/0"]
	if iv.AISystem != "credit" || iv.Project != "risk" || iv.ObjectName != "credit-model" || iv.ObjectKind != "InferenceEndpoint" || iv.ObjectUID != "pod-uid" {
		t.Fatalf("lost attribution: %+v", iv)
	}
}
