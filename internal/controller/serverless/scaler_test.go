package serverless

import (
	"context"
	"testing"
	"time"
)

func TestSize(t *testing.T) {
	now := time.Now()
	workers := []Worker{{ID: "busy", Busy: true}, {ID: "idle", IdleSince: now.Add(-time.Minute)}, {ID: "warm", IdleSince: now}}
	for _, c := range []struct {
		name                    string
		queue                   int64
		min, max, want, deleted int
		suspend                 bool
	}{
		{"zero", 0, 0, 10, 0, 1, false}, {"bound", 100, 0, 4, 4, 0, false}, {"minimum", 0, 2, 4, 2, 1, false}, {"suspended", 10, 2, 4, 0, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := Size(now, Policy{Min: c.min, Max: c.max, JobsPerWorker: 1, IdleTimeout: time.Second, Suspended: c.suspend}, Snapshot{InQueue: c.queue, Workers: workers})
			if p.Desired != c.want || len(p.Delete) != c.deleted {
				t.Fatalf("%+v", p)
			}
			for _, id := range p.Delete {
				if id == "busy" {
					t.Fatal("busy worker selected")
				}
			}
		})
	}
}

type actions struct{ deleted []string }

func (a *actions) Drain(context.Context, string) (bool, error) { return false, nil }
func (a *actions) DeletePod(_ context.Context, id string) error {
	a.deleted = append(a.deleted, id)
	return nil
}
func (a *actions) Ensure(context.Context, int) error { return nil }
func TestClaimAfterSnapshot(t *testing.T) {
	a := &actions{}
	if e := Apply(t.Context(), a, Plan{Delete: []string{"became-busy"}}); e != nil {
		t.Fatal(e)
	}
	if len(a.deleted) > 0 {
		t.Fatal("deleted worker after a concurrent claim")
	}
}
