package meteragent

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var safetyReleases = prometheus.NewGauge(prometheus.GaugeOpts{Name: "cozyai_meter_agent_finalizer_releases_total", Help: "Durable count of safety-valve finalizer releases."})
var spoolPending = prometheus.NewGauge(prometheus.GaugeOpts{Name: "cozyai_meter_agent_pending_intervals", Help: "Interval states awaiting durable meter acknowledgement."})
var heartbeatSkew = prometheus.NewGauge(prometheus.GaugeOpts{Name: "cozyai_meter_agent_future_heartbeat_seconds", Help: "Node heartbeat ahead of agent wall clock; clock synchronization must stay below 100ms."})

func init() { metrics.Registry.MustRegister(safetyReleases, spoolPending, heartbeatSkew) }
func (a *Agent) updateMetrics() {
	safetyReleases.Set(float64(a.Spool.State.SafetyReleases))
	pending := 0
	for _, r := range a.Spool.State.Records {
		if r.Acked < r.Interval.Sequence {
			pending++
		}
	}
	spoolPending.Set(float64(pending))
}
