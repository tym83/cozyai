package worker

import (
	"sync"
	"time"
)

const (
	taskDeadline = 6 * time.Minute
	// MaxTaskSilence bounds a stuck operation including its independent cleanup.
	MaxTaskSilence = 7 * time.Minute
	// MaxSupervisorSilence bounds stale configuration/credential supervision.
	MaxSupervisorSilence = 10 * time.Second
)

type taskProgress struct {
	interval            time.Duration
	started, finished   time.Time
	running, successful bool
}

// Progress exposes only runtime health, never source names, content or errors.
// Readiness is not proof that all documents are indexed or ACLs synchronized.
type Progress struct {
	mu        sync.RWMutex
	active    bool
	heartbeat time.Time
	tasks     []taskProgress
}

func (p *Progress) start(tasks []task, now time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active = len(tasks) > 0
	p.heartbeat = now
	p.tasks = make([]taskProgress, len(tasks))
	for i, t := range tasks {
		p.tasks[i] = taskProgress{interval: t.interval, finished: now}
	}
}

func (p *Progress) beat(now time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.heartbeat = now
}

func (p *Progress) stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active = false
}

func (p *Progress) begin(index int, now time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tasks[index].started = now
	p.tasks[index].running = true
}

func (p *Progress) finish(index int, now time.Time, err error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tasks[index].finished = now
	p.tasks[index].running = false
	p.tasks[index].successful = err == nil
}

// Healthy remains true during retryable dependency failures, but not after a
// stuck task/supervisor, credential rotation, cancellation or runtime shutdown.
func (p *Progress) Healthy(now time.Time) bool { healthy, _ := p.status(now); return healthy }

// Ready requires a successful pass from every processing/discovery task and a
// live supervisor. In-flight work retains its previous result until completion.
func (p *Progress) Ready(now time.Time) bool { _, ready := p.status(now); return ready }

func (p *Progress) status(now time.Time) (bool, bool) {
	if p == nil {
		return false, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.active || now.Before(p.heartbeat) || now.Sub(p.heartbeat) >= MaxSupervisorSilence {
		return false, false
	}
	ready := true
	for _, t := range p.tasks {
		last, limit := t.finished, t.interval+MaxSupervisorSilence
		if t.running {
			last, limit = t.started, MaxTaskSilence
		}
		if now.Before(last) || now.Sub(last) >= limit {
			return false, false
		}
		if !t.successful {
			ready = false
		}
	}
	return true, ready
}
