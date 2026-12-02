package meter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/tym83/cozyai/internal/store"
)

type Server struct {
	Addr    string
	Handler http.Handler
}

func (s Server) NeedLeaderElection() bool { return false }
func (s Server) Start(ctx context.Context) error {
	server := &http.Server{Addr: s.Addr, Handler: s.Handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute}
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
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	lastDay := time.Time{}
	for {
		// A failed charge never prevents enforcement for otherwise healthy tenants.
		if err := l.Service.Settle(ctx); err != nil {
			slog.Error("settle usage", "error", err)
		}
		if err := l.Service.Enforce(ctx, l.Kube, time.Now().UTC()); err != nil {
			enforcementErrors.Inc()
			slog.Error("enforce usage policies", "error", err)
		}
		day := time.Now().UTC().Truncate(24 * time.Hour)
		if !day.Equal(lastDay) {
			rows, err := l.Service.Store.ListIntervalsOverlapping(ctx, "", "", day.Add(-24*time.Hour), day)
			if err != nil {
				slog.Error("reconciliation list", "error", err)
			} else {
				clusters := map[string]bool{}
				for _, r := range rows {
					clusters[r.WorkloadCluster] = true
				}
				ok := true
				for cluster := range clusters {
					report, err := l.Service.Reconcile(ctx, EventSource{Store: l.Service.Store}, cluster, day.Add(-24*time.Hour), day)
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
			}
		}
		if l.SinkURL != "" {
			for _, stream := range []store.ExportStream{store.StreamIntervals, store.StreamTokens} {
				if err := l.Service.Deliver(ctx, "cloudevents", l.SinkURL, l.SinkToken, stream); err != nil {
					slog.Error("export CloudEvents", "error", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
