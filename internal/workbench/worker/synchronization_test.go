package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPendingSynchronizationIsQuietAndNotReady(t *testing.T) {
	for _, tt := range []struct {
		name           string
		err            error
		wantDiagnostic int32
	}{
		{"pending", errSynchronizationPending, 0},
		{"database", errors.New("private database failure"), 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var diagnostics atomic.Int32
			progress := &Progress{}
			tasks := []task{{name: "synchronization", interval: time.Second, run: func(context.Context) error {
				cancel()
				return tt.err
			}}}
			err := runTasks(ctx, func() error { return nil }, func(stage string) {
				if stage != "synchronization" {
					t.Error("unexpected diagnostic payload")
				}
				diagnostics.Add(1)
			}, progress, tasks)
			if !errors.Is(err, context.Canceled) || diagnostics.Load() != tt.wantDiagnostic {
				t.Fatalf("incorrect loop result: %v, diagnostics=%d", err, diagnostics.Load())
			}
			if progress.Ready(time.Now()) {
				t.Fatal("pending/stopped synchronization is ready")
			}
		})
	}
}
