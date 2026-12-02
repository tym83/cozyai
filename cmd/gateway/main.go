// Command gateway serves the OpenAI-compatible model API.
package main

import (
	"context"
	"flag"
	"github.com/tym83/cozyai/internal/gateway/run"
	"github.com/tym83/cozyai/internal/telemetry"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	defer telemetry.Start("gateway")()
	var o run.Options
	flag.StringVar(&o.ConfigFile, "config", "/etc/gateway/config.json", "Mounted gateway ConfigMap JSON")
	flag.StringVar(&o.PepperDir, "pepper-dir", "/etc/gateway/pepper", "Mounted HMAC Secret directory")
	flag.StringVar(&o.DatabaseFile, "database-file", "/etc/gateway/credentials/database-url", "Database URL Secret file")
	flag.StringVar(&o.ValkeyFile, "valkey-file", "/etc/gateway/credentials/valkey-url", "Valkey URL Secret file")
	flag.StringVar(&o.SpoolDir, "spool", "/var/lib/gateway", "Usage journal directory")
	flag.StringVar(&o.PublicAddress, "listen", ":8080", "Public address")
	flag.StringVar(&o.HealthAddress, "health-listen", ":8081", "Probe and metrics address")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run.Run(ctx, o); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}
