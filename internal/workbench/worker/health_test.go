package worker

import (
	"errors"
	"testing"
	"time"
)

func TestProgressRequiresEveryTaskAndStopsOnRotation(t *testing.T) {
	now := time.Now()
	p := &Progress{}
	if p.Healthy(now) || p.Ready(now) {
		t.Fatal("unstarted worker healthy")
	}
	p.start([]task{{interval: time.Second}, {interval: time.Second}}, now)
	if !p.Healthy(now) || p.Ready(now) {
		t.Fatal("startup health incorrect")
	}
	p.begin(0, now)
	p.finish(0, now, nil)
	if p.Ready(now) {
		t.Fatal("one task masked another unstarted task")
	}
	p.begin(1, now)
	p.finish(1, now, errors.New("private failure"))
	if !p.Healthy(now) || p.Ready(now) {
		t.Fatal("retryable failure confused with dead worker")
	}
	p.begin(1, now)
	p.finish(1, now, nil)
	if !p.Ready(now) {
		t.Fatal("successful tasks not ready")
	}
	p.stop()
	if p.Ready(now) || p.Healthy(now) {
		t.Fatal("stopped worker remained healthy")
	}
}

func TestProgressBoundsStuckTasksAndSupervisor(t *testing.T) {
	now := time.Now()
	p := &Progress{}
	p.start([]task{{interval: time.Second}}, now)
	p.begin(0, now)
	p.finish(0, now, nil)
	p.begin(0, now)
	p.beat(now.Add(MaxTaskSilence - time.Second))
	if !p.Ready(now.Add(MaxTaskSilence - time.Second)) {
		t.Fatal("bounded in-flight work rejected")
	}
	p.beat(now.Add(MaxTaskSilence))
	if p.Healthy(now.Add(MaxTaskSilence)) {
		t.Fatal("stuck task remained healthy")
	}
	p.start([]task{{interval: time.Second}}, now)
	p.finish(0, now, nil)
	if p.Healthy(now.Add(MaxSupervisorSilence)) || p.Healthy(now.Add(-time.Second)) {
		t.Fatal("stale or future supervisor accepted")
	}
	p.beat(now.Add(12 * time.Second))
	if p.Healthy(now.Add(12 * time.Second)) {
		t.Fatal("stopped scheduling remained healthy")
	}
}
