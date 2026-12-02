// Package stub runs a placeholder process for binaries whose business
// logic is not implemented yet: it serves health and metrics endpoints so
// that charts, probes and image pipelines can be exercised end to end.
package stub

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/tym83/cozyai/internal/telemetry"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/tym83/cozyai/internal/version"
)

// Main parses the common flags and serves /healthz, /readyz and /metrics
// until SIGTERM. Component flags are registered by the caller on fs first.
func Main(component string, fs *flag.FlagSet, args []string) int {
	addr := fs.String("probe-addr", ":8081", "address of /healthz, /readyz and /metrics")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Println(component, version.Version)
		return 0
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("component", component, "version", version.Version)

	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        "cozyai_build_info",
		Help:        "Build information of the component.",
		ConstLabels: prometheus.Labels{"component": component, "version": version.Version},
	}, func() float64 { return 1 }))
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }
	mux.HandleFunc("/healthz", ok)
	mux.HandleFunc("/readyz", ok)
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	srv := &http.Server{Addr: *addr, Handler: telemetry.HTTP(component+".request", mux), ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("starting placeholder: business logic is not implemented yet", "probeAddr", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("serve", "err", err)
		return 1
	}
	return 0
}
