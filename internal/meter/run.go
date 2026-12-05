package meter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/tym83/cozyai/internal/telemetry"

	"github.com/tym83/cozyai/internal/store"
)

type Server struct {
	Addr    string
	Handler http.Handler
}

func (s Server) NeedLeaderElection() bool { return false }
func (s Server) Start(ctx context.Context) error {
	server := &http.Server{Addr: s.Addr, Handler: telemetry.HTTP("meter.request", s.Handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	err := server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type Loop struct {
	Service            *Service
	Kube               *Kubernetes
	Every              time.Duration
	SinkURL, SinkToken string
}

func (l *Loop) NeedLeaderElection() bool { return true }
func (l *Loop) Start(ctx context.Context) error {
	every := l.Every
	if every <= 0 {
		every = 10 * time.Second
	}
	var wg sync.WaitGroup
	periodic := func(interval, timeout time.Duration, work func(context.Context)) {
		wg.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				pass, cancel := context.WithTimeout(ctx, timeout)
				work(pass)
				cancel()
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	// Slow export and reconciliation never delay the prepaid enforcement clock.
	periodic(every, 20*time.Second, func(pass context.Context) {
		if err := l.Service.Enforce(pass, l.Kube, time.Now().UTC()); err != nil {
			enforcementErrors.Inc()
			slog.Error("enforce usage policies", "error", err)
		}
	})
	periodic(every, 30*time.Second, func(pass context.Context) {
		if err := l.Service.Settle(pass); err != nil {
			slog.Error("settle usage", "error", err)
		}
	})
	if l.SinkURL != "" {
		periodic(time.Minute, 50*time.Second, func(pass context.Context) {
			for _, stream := range []store.ExportStream{store.StreamIntervals, store.StreamTokens} {
				if err := l.Service.Deliver(pass, "cloudevents", l.SinkURL, l.SinkToken, stream); err != nil {
					slog.Error("export CloudEvents", "error", err)
				}
			}
		})
	}
	lastDay := time.Time{}
	periodic(time.Hour, 10*time.Minute, func(pass context.Context) {
		day := time.Now().UTC().Truncate(24 * time.Hour)
		if day.Equal(lastDay) {
			return
		}
		rows, err := l.Service.Store.ListIntervalsOverlapping(pass, "", "", day.Add(-24*time.Hour), day)
		if err != nil {
			slog.Error("reconciliation list", "error", err)
			return
		}
		clusters := map[string]bool{}
		for _, r := range rows {
			clusters[r.WorkloadCluster] = true
		}
		ok := true
		for cluster := range clusters {
			report, err := l.Service.Reconcile(pass, EventSource{Store: l.Service.Store}, cluster, day.Add(-24*time.Hour), day)
			if err != nil {
				ok = false
				slog.Error("reconcile usage", "cluster", cluster, "error", err)
			} else if report.Alert {
				slog.Warn("meter drift exceeds budget", "cluster", cluster, "report", report)
			}
		}
		if ok {
			lastDay = day
		}
	})
	wg.Wait()
	return nil
}
