package meter

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var driftPercent = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "cozyai_meter_reconciliation_drift_percent", Help: "Absolute lifetime drift versus independent evidence."}, []string{"cluster", "capacity"})
var missingEvidence = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "cozyai_meter_reconciliation_missing_evidence", Help: "Billable objects without independent lifetime evidence."}, []string{"cluster"})
var enforcementErrors = prometheus.NewCounter(prometheus.CounterOpts{Name: "cozyai_meter_enforcement_errors_total", Help: "Failed policy enforcement passes."})

func init() { metrics.Registry.MustRegister(driftPercent, missingEvidence, enforcementErrors) }
