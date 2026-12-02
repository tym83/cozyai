// Package serverless implements sizing for the leader-elected controller. It
// talks to the serverless API, never its database or component package.
package serverless

import (
	"context"
	"time"
)

type Worker struct {
	ID        string
	IdleSince time.Time
	Busy      bool
	Stop      bool
}
type Snapshot struct {
	InQueue, InProgress int64
	Workers             []Worker
}
type Policy struct {
	Min, Max, JobsPerWorker int
	IdleTimeout             time.Duration
	Suspended               bool
}
type Plan struct {
	Desired int
	Delete  []string
	Stop    []string
}

// Size selects specific idle workers. Stop is separate: these workers ignored
// cancellation/timeout, so their removal is explicitly requested by the API.
func Size(now time.Time, p Policy, q Snapshot) Plan {
	p.JobsPerWorker = max(1, p.JobsPerWorker)
	p.Min = max(0, p.Min)
	p.Max = max(p.Min, p.Max)
	desired := int((q.InQueue + q.InProgress + int64(p.JobsPerWorker) - 1) / int64(p.JobsPerWorker))
	desired = max(p.Min, min(p.Max, desired))
	if p.Suspended {
		desired = 0
	}
	out := Plan{Desired: desired}
	remaining := len(q.Workers)
	for _, w := range q.Workers {
		if w.Stop {
			out.Stop = append(out.Stop, w.ID)
			remaining--
		}
	}
	for _, w := range q.Workers {
		if w.Stop || w.Busy || remaining <= desired {
			continue
		}
		if !p.Suspended && now.Sub(w.IdleSince) < p.IdleTimeout {
			continue
		}
		out.Delete = append(out.Delete, w.ID)
		remaining--
	}
	return out
}

// Actions is supplied by the controller: Drain atomically fences job take;
// DeletePod removes the named pod in the resolved workload cluster. Ensure
// creates missing workers, never lowers a Deployment replica count.
type Actions interface {
	Drain(context.Context, string) (bool, error)
	DeletePod(context.Context, string) error
	Ensure(context.Context, int) error
}

func Apply(ctx context.Context, a Actions, p Plan) error {
	for _, id := range p.Stop {
		if e := a.DeletePod(ctx, id); e != nil {
			return e
		}
	}
	for _, id := range p.Delete {
		ok, e := a.Drain(ctx, id)
		if e != nil {
			return e
		}
		if ok {
			if e = a.DeletePod(ctx, id); e != nil {
				return e
			}
		}
	}
	return a.Ensure(ctx, p.Desired)
}
