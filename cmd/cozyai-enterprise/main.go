// Command cozyai-enterprise exports tenant inventories using Kubernetes RBAC.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/enterprise"
	"github.com/tym83/cozyai/internal/telemetry"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"net/url"
	"os"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"time"
)

func main() {
	defer telemetry.Start("cozyai-enterprise")()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	ns := flag.String("namespace", "", "Tenant tier namespace (required)")
	format := flag.String("format", "eu-ai-act", "eu-ai-act, bank-csv, shadow-ai, sr11-7, nist-rmf, nydfs-access, sox-itgc")
	lookback := flag.Duration("lookback", 30*24*time.Hour, "Usage observation window when COZYAI_DATABASE_URL is set")
	from := flag.String("from", "", "SOX interval start, RFC3339 inclusive")
	to := flag.String("to", "", "SOX interval end, RFC3339 exclusive")
	org := flag.String("organization", "", "SOX AEP organization")
	bucket := flag.String("audit-bucket", "", "Audit bucket for read-only Object Lock verification")
	years := flag.Uint("retention-years", 5, "Minimum audit retention in calendar years")
	keyAdminURL := flag.String("key-admin-url", "", "HTTPS gateway origin for API-issued key rights; token in COZYAI_KEY_ADMIN_TOKEN")
	flag.Parse()
	if *format == "audit-retention" {
		u, err := url.Parse(os.Getenv("COZYAI_AUDIT_S3_ENDPOINT"))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("COZYAI_AUDIT_S3_ENDPOINT must be HTTPS")
		}
		c, err := minio.New(u.Host, &minio.Options{Secure: true, Creds: credentials.NewEnvAWS()})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := audit.CheckRetention(ctx, c, *bucket, *years); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"bucket": *bucket, "minimumYears": *years, "defaultComplianceRetentionVerified": true})
	}
	if *ns == "" {
		return fmt.Errorf("namespace is required")
	}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	if err := rbac.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	cfg.Timeout = 30 * time.Second
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if *format == "nydfs-access" {
		grants, err := enterprise.AccessReview(ctx, c, *ns)
		if err != nil {
			return err
		}
		declared, err := enterprise.DeclaredKeyGrants(ctx, c, *ns)
		if err != nil {
			return err
		}
		evidence := enterprise.AccessEvidence{RBAC: grants, DeclaredKeys: declared, RuntimeKeys: []enterprise.KeyGrant{}}
		limitations := []string{"Group membership must be joined with an IdP snapshot; external authorizers require separate review. Empty allowedModels means every model visible to the tenant."}
		if *keyAdminURL != "" {
			evidence.RuntimeKeys, err = enterprise.GatewayKeyGrants(ctx, nil, *keyAdminURL, os.Getenv("COZYAI_KEY_ADMIN_TOKEN"), *ns)
			if err != nil {
				return err
			}
			evidence.RuntimeKeysIncluded = true
		} else {
			limitations = append(limitations, "Runtime key rights were not requested; use --key-admin-url for complete gateway key coverage.")
		}
		return json.NewEncoder(os.Stdout).Encode(enterprise.Report("cozyai.nydfs-access/v1", *ns, "Kubernetes RBAC/APIKey and gateway admin API", evidence, limitations...))
	}
	if *format == "sox-itgc" {
		if *ns != "tenant-"+*org {
			return fmt.Errorf("SOX namespace must equal tenant-<organization>")
		}
		start, err := time.Parse(time.RFC3339, *from)
		if err != nil {
			return err
		}
		end, err := time.Parse(time.RFC3339, *to)
		if err != nil {
			return err
		}
		records, err := enterprise.ChangeEvidenceForPeriod(ctx, c, *org, start, end)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(enterprise.Report("cozyai.sox-itgc/v1", *ns, "Kubernetes AEP ChangeRequest API", records, "Period ["+*from+","+*to+"); snapshot of retained objects, not a reconstruction of deleted history. Desired payload is hashed to exclude credentials."))
	}
	inv, err := enterprise.Discover(ctx, c, *ns)
	if err != nil {
		return err
	}
	if dsn := os.Getenv("COZYAI_DATABASE_URL"); dsn != "" {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			return err
		}
		defer pool.Close()
		if *lookback <= 0 {
			return fmt.Errorf("positive lookback required")
		}
		if err = enterprise.ObserveUsage(ctx, pool, *ns, time.Now().Add(-*lookback), &inv); err != nil {
			return err
		}
	}
	switch *format {
	case "sr11-7":
		return json.NewEncoder(os.Stdout).Encode(enterprise.Report("cozyai.sr11-7/v1", *ns, "AISystem inventory", inv.Systems, "Control evidence, not a compliance certification; retain retired AISystem records."))
	case "nist-rmf":
		return json.NewEncoder(os.Stdout).Encode(enterprise.Report("cozyai.nist-rmf/v1", *ns, "NIST AI RMF 1.0 / AI 600-1", enterprise.RMF(inv.Systems), "Function-level implementation mapping; organizational and generative-AI risk assessments require human evidence."))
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
