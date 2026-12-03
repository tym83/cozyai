// Command cozyai-enterprise exports tenant inventories using Kubernetes RBAC.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/enterprise"
	"k8s.io/apimachinery/pkg/runtime"
	"os"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	ns := flag.String("namespace", "", "Tenant tier namespace (required)")
	format := flag.String("format", "eu-ai-act", "eu-ai-act, bank-csv or shadow-ai")
	lookback := flag.Duration("lookback", 30*24*time.Hour, "Usage observation window when COZYAI_DATABASE_URL is set")
	flag.Parse()
	if *ns == "" {
		return fmt.Errorf("namespace is required")
	}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	inv, err := enterprise.Discover(context.Background(), c, *ns)
	if err != nil {
		return err
	}
	if dsn := os.Getenv("COZYAI_DATABASE_URL"); dsn != "" {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			return err
		}
		defer pool.Close()
		if *lookback <= 0 {
			return fmt.Errorf("positive lookback required")
		}
		if err = enterprise.ObserveUsage(context.Background(), pool, *ns, time.Now().Add(-*lookback), &inv); err != nil {
			return err
		}
	}
	switch *format {
	case "eu-ai-act":
		return enterprise.EUExport(os.Stdout, inv.Systems)
	case "bank-csv":
		return enterprise.BankCSV(os.Stdout, inv.Systems)
	case "shadow-ai":
		return json.NewEncoder(os.Stdout).Encode(inv.Shadow)
	default:
		return fmt.Errorf("unknown format %s", *format)
	}
}
