package meter

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// LifetimeSource is independent of the interval capture path. Production uses
// API server kubelet Events; audit-log and kubelet adapters can provide stronger
// observations without changing reconciliation. Missing evidence is not success.
type LifetimeSource interface {
	Lifetimes(context.Context, string, time.Time, time.Time) ([]Lifetime, error)
}
type Lifetime struct {
	UID        string
	Start, End time.Time
	Dedicated  bool
}
type EventSource struct{ Store store.MeterStore }

func (e EventSource) Lifetimes(ctx context.Context, cluster string, from, to time.Time) ([]Lifetime, error) {
	events, err := e.Store.ListLifecycle(ctx, cluster, time.Unix(0, 0), to)
	if err != nil {
		return nil, err
	}
	byUID := map[string]Lifetime{}
	for _, event := range events {
		l := byUID[event.ObjectUID]
		l.UID = event.ObjectUID
		l.Dedicated = event.Product == string(usage.ProductVM) || event.Product == string(usage.ProductWarmNode)
		switch event.Reason {
		case "Started":
			if l.Start.IsZero() || event.At.Before(l.Start) {
				l.Start = event.At
			}
		case "Killing":
			if event.At.After(l.End) {
				l.End = event.At
			}
		}
		byUID[l.UID] = l
	}
	var out []Lifetime
	for _, l := range byUID {
		if !l.Start.IsZero() && !l.End.IsZero() && l.End.After(from) {
			out = append(out, l)
		}
	}
	return out, nil
}

type Drift struct {
	SharedPercent    float64 `json:"sharedPercent"`
	DedicatedPercent float64 `json:"dedicatedPercent"`
	MissingEvidence  int     `json:"missingEvidence"`
	Compared         int     `json:"compared"`
	Alert            bool    `json:"alert"`
}

func (s *Service) Reconcile(ctx context.Context, source LifetimeSource, cluster string, from, to time.Time) (Drift, error) {
	out := Drift{}
	lifetimes, err := source.Lifetimes(ctx, cluster, from, to)
	if err != nil {
		return out, err
	}
	rows, err := s.Store.ListIntervalsOverlapping(ctx, "", cluster, from, to)
	if err != nil {
		return out, err
	}
	measured := map[string]float64{}
	dedicated := map[string]bool{}
	for _, iv := range rows {
		if !iv.Billable {
			continue
		}
		uid := iv.ObjectUID
		if uid == "" {
			uid = strings.Split(iv.IntervalID, "/")[0]
		}
		end := iv.CheckpointAt
		if iv.End != nil {
			end = *iv.End
		}
		start := iv.Start
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if end.After(start) {
			measured[uid] += end.Sub(start).Seconds()
		}
		dedicated[uid] = iv.Product == usage.ProductVM || iv.Product == usage.ProductWarmNode
	}
	var total, delta [2]float64
	for _, l := range lifetimes {
		start, end := l.Start, l.End
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if !end.After(start) {
			continue
		}
		i := 0
		if l.Dedicated || dedicated[l.UID] {
			i = 1
		}
		expected := end.Sub(start).Seconds()
		total[i] += expected
		delta[i] += math.Abs(measured[l.UID] - expected)
		delete(measured, l.UID)
		out.Compared++
	}
	out.MissingEvidence = len(measured)
	if total[0] > 0 {
		out.SharedPercent = 100 * delta[0] / total[0]
	}
	if total[1] > 0 {
		out.DedicatedPercent = 100 * delta[1] / total[1]
	}
	out.Alert = out.MissingEvidence > 0 || out.SharedPercent > 0.5 || out.DedicatedPercent > 0.1
	driftPercent.WithLabelValues(cluster, "shared").Set(out.SharedPercent)
	driftPercent.WithLabelValues(cluster, "dedicated").Set(out.DedicatedPercent)
	missingEvidence.WithLabelValues(cluster).Set(float64(out.MissingEvidence))
	body, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	_, err = s.Store.SaveReconciliation(ctx, store.ReconciliationReport{WorkloadCluster: cluster, WindowStart: from, WindowEnd: to, Report: body})
	return out, err
}
