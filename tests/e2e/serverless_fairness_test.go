//go:build e2e

package e2e

import (
	_ "embed"
	"encoding/json"
	"testing"
	"time"
)

//go:embed jobs/fairness.py
var fairnessScript string

func queueFairness(t *testing.T, r *result) {
	flood := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 1, 2)
	control := serverlessFixture(t, "tenant-aicust2", "2.4.1", false, 1, 2)
	// Warm both queues so cold image pulls cannot distort the baseline.
	for _, f := range []*slsFixture{flood, control} {
		id := f.submit(t, map[string]any{"echo": "warm"}, nil)
		f.state(t, id, "COMPLETED", 3*time.Minute)
	}
	raw := pythonJob(t, r, fairnessScript, map[string]any{"floodEndpoint": flood.id, "controlEndpoint": control.id, "controlKey": control.key}, flood.key, 30*time.Minute)
	var metrics struct {
		Submitted    int       `json:"submitted"`
		UniqueIDs    int       `json:"uniqueIDs"`
		Baseline     []float64 `json:"baselineMilliseconds"`
		Loaded       []float64 `json:"loadedMilliseconds"`
		BaselineMean float64   `json:"baselineMean"`
		LoadedMean   float64   `json:"loadedMean"`
	}
	if json.Unmarshal(raw, &metrics) != nil {
		t.Fatal("invalid fairness measurements")
	}
	r.Measured["fairness"] = metrics
	if metrics.Submitted != 10000 || metrics.UniqueIDs != 10000 || len(metrics.Baseline) != 100 || len(metrics.Loaded) != 100 {
		t.Fatal("fairness sample or flood count incomplete")
	}
	if metrics.BaselineMean <= 0 {
		t.Fatal("baseline is below measurement resolution; cannot establish a 20% bound")
	}
	increase := metrics.LoadedMean/metrics.BaselineMean - 1
	r.Measured["latencyIncrease"] = increase
	if increase > 0.20 {
		t.Errorf("customer 2 latency increased %.2f%%, maximum 20%%", 100*increase)
	}
}
func init() { drivers["B6"] = queueFairness }
