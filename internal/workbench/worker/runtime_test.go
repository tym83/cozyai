package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeJoinsTasksOnRotation(t *testing.T) {
	var started, finished atomic.Int32
	var changed atomic.Bool
	taskCount := int32(3)
	tasks := make([]task, taskCount)
	for i := range tasks {
		tasks[i] = task{name: "test", interval: time.Minute, run: func(ctx context.Context) error {
			if started.Add(1) == taskCount {
				changed.Store(true)
			}
			<-ctx.Done()
			finished.Add(1)
			return ctx.Err()
		}}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := runTasks(ctx, func() error {
		if changed.Load() {
			return ErrConfig
		}
		return nil
	}, nil, tasks)
	if !errors.Is(err, ErrConfig) || finished.Load() != taskCount {
		t.Fatal("rotation did not stop/join tasks", err, finished.Load())
	}
}

func TestRuntimeRejectsStaleConfigBeforeTasks(t *testing.T) {
	err := runTasks(t.Context(), func() error { return ErrConfig }, nil, []task{{run: func(context.Context) error { t.Fatal("task started with stale config"); return nil }}})
	if !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
}

func TestRuntimeDiagnosticExcludesUnderlyingError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reported string
	err := runTasks(ctx, func() error { return nil }, func(stage string) { reported = stage; cancel() }, []task{{name: "discovery", interval: time.Second, run: func(context.Context) error { return errors.New("private upstream response") }}})
	if !errors.Is(err, context.Canceled) || reported != "discovery" {
		t.Fatal("diagnostic or cancellation changed", err, reported)
	}
}
