// Command controller reconciles platform resources with leader election.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/go-logr/logr"

	"github.com/tym83/cozyai/internal/telemetry"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/controller/aisystem"
	"github.com/tym83/cozyai/internal/controller/approval"
	"github.com/tym83/cozyai/internal/controller/bootstrap"
	"github.com/tym83/cozyai/internal/controller/contentkeys"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/controller/gpupod"
	"github.com/tym83/cozyai/internal/controller/inference"
	"github.com/tym83/cozyai/internal/controller/model"
	"github.com/tym83/cozyai/internal/controller/sandbox"
	"github.com/tym83/cozyai/internal/controller/training"
	"github.com/tym83/cozyai/internal/controller/volume"
	"github.com/tym83/cozyai/internal/gitops"
	"github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/version"
	"github.com/tym83/cozyai/internal/workload"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	opts := core.Options{}.WithDefaults()
	baoURL := flag.String("content-transit-url", "", "Enable AISystem key deletion using this OpenBao HTTPS URL")
	baoToken := flag.String("content-transit-token", "/etc/cozyai/content/transit-token", "Transit deletion token file")
	contentDB := flag.String("content-database-file", "/etc/cozyai/credentials/database-url", "Content journal database URL file")
	var showVersion, backendProxy, metricsProxy bool
	var metricsUpstreamPort int
	flag.BoolVar(&metricsProxy, "metrics-proxy", false, "Expose only engine metrics")
	flag.IntVar(&metricsUpstreamPort, "metrics-upstream-port", 8000, "Local engine metrics port")
	flag.BoolVar(&backendProxy, "backend-proxy", false, "Run the authenticated workload backend proxy")
	flag.BoolVar(&showVersion, "version", false, "Print build version")
	flag.StringVar(&opts.ControllerNamespace, "namespace", opts.ControllerNamespace, "Platform namespace")
	flag.StringVar(&opts.ProviderNamespace, "provider-namespace", opts.ProviderNamespace, "Provider workload namespace")
	flag.StringVar(&opts.SandboxDNSImage, "sandbox-dns-image", "", "Digest-pinned CoreDNS image for sandbox-local DNS")
	flag.StringVar(&opts.Domain, "domain", "", "Platform domain")
	flag.StringVar(&opts.WorkloadIngressClass, "workload-ingress-class", "nginx", "Workload ingress class")
	flag.StringVar(&opts.WorkloadIngressIssuer, "workload-ingress-issuer", "letsencrypt-prod", "Workload ClusterIssuer")
	flag.StringVar(&opts.WorkloadIngressNamespace, "workload-ingress-namespace", "ingress-nginx", "Workload ingress controller namespace")
	flag.StringVar(&opts.Images.BackendProxy, "backend-proxy-image", "", "Controller image used for authenticated backend proxy")
	flag.StringVar(&opts.Images.Downloader, "downloader-image", "", "Digest-pinned model downloader image")
	flag.StringVar(&opts.Images.VLLMGPU, "vllm-gpu-image", "", "Digest-pinned vLLM GPU image")
	flag.UintVar(&opts.VLLMCPUKVCacheGiB, "vllm-cpu-kv-cache-gib", 0, "Explicit CPU vLLM KV cache size in GiB (0 keeps runtime automatic sizing)")
	flag.StringVar(&opts.Images.VLLMCPU, "vllm-cpu-image", "", "Digest-pinned vLLM CPU image")
	flag.StringVar(&opts.Images.RedTeam, "redteam-image", "", "Digest-pinned red-team runner image")
	flag.StringVar(&opts.Images.Triton, "triton-image", "", "Digest-pinned Triton image")
	var meterURL string
	flag.StringVar(&meterURL, "meter-url", "http://cozyai-meter:8090", "Meter admission API")
	flag.StringVar(&opts.ModelBucket, "model-bucket", "", "Destination model bucket")
	flag.StringVar(&opts.ModelBucketEndpoint, "model-bucket-endpoint", "", "S3-compatible destination endpoint")
	flag.StringVar(&opts.ModelBucketSecret, "model-bucket-secret", "cozyai-model-bucket", "Credential Secret in workload namespace")
	flag.StringVar(&opts.HFEndpoint, "hf-endpoint", "", "Hugging Face mirror endpoint")
	flag.BoolVar(&opts.AutoApproveModels, "auto-approve-tenant-models", false, "Approve scanned tenant models without remote code")
	flag.StringVar(&opts.ValkeyURL, "valkey-url", "", "Valkey connection URL; prefer VALKEY_URL Secret environment")
	flag.Func("model-bucket-cidrs", "Comma-separated fixed destination CIDRs", func(value string) error { opts.ModelBucketCIDRs = strings.Split(value, ","); return nil })
	flag.StringVar(&opts.DNSNamespace, "dns-namespace", opts.DNSNamespace, "Workload cluster DNS namespace")
	flag.StringVar(&opts.MonitoringNamespace, "monitoring-namespace", "monitoring", "Workload Prometheus namespace")
	flag.BoolVar(&opts.ServiceMonitors, "service-monitors", false, "Create ServiceMonitor resources")
	flag.Func("model-bucket-port", "Destination model bucket TCP port", func(value string) error {
		n, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return err
		}
		opts.ModelBucketPort = int32(n)
		return nil
	})
	flag.StringVar(&opts.GPUPodProxyDomain, "gpupod-proxy-domain", "", "HTTP proxy domain in workload clusters")
	flag.StringVar(&opts.GPUPodHostTemplate, "gpupod-host-template", "", "Go template with Name, Tenant and Domain")
	flag.StringVar(&opts.GPUPodIngressClass, "gpupod-ingress-class", "", "Workload ingress class")
	flag.StringVar(&opts.GPUPodTLSSecret, "gpupod-tls-secret", "", "Wildcard TLS Secret in each workload namespace")
	flag.StringVar(&opts.GPUPodClusterIssuer, "gpupod-cluster-issuer", "", "Workload cert-manager ClusterIssuer")
	flag.StringVar(&opts.GPUPodSSHAddress, "gpupod-ssh-address", "", "Shared provider SSH host:port")
	flag.StringVar(&opts.GPUPodTCPDomain, "gpupod-tcp-domain", "", "Shared provider TCP SNI domain")
	flag.IntVar(&opts.GPUPodTCPPort, "gpupod-tcp-port", 443, "Shared provider TLS TCP port")
	certs := flag.String("gitops-webhook-cert-dir", "", "Enable GitOps webhook with TLS certificates in this directory")
	trusted := flag.String("gitops-trusted-users", "", "Comma-separated exact reconciler identities allowed to write GitOps objects")
	flag.StringVar(&opts.Images.Evaluation, "evaluation-image", "", "Digest-pinned evaluation runner image")
	flag.StringVar(&opts.WorkloadTelemetrySecret, "workload-telemetry-secret", "", "Namespace-local workload OTEL Secret name")
	flag.Func("workload-telemetry-cidrs", "Fixed Collector destination CIDRs on HTTPS port 443", func(value string) error {
		if value != "" {
			opts.WorkloadTelemetryCIDRs = strings.Split(value, ",")
		}
		return nil
	})
	flag.Parse()
	if opts.ValkeyURL == "" {
		opts.ValkeyURL = os.Getenv("VALKEY_URL")
	}
	component := "controller"
	if backendProxy {
		component = "backend-proxy"
	} else if metricsProxy {
		component = "metrics-proxy"
	}
	shutdown, telemetryErr := telemetry.Start(component)
	if telemetryErr != nil {
		return fmt.Errorf("start telemetry: %w", telemetryErr)
	}
	defer shutdown()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if backendProxy || metricsProxy {
		return runBackendProxy(metricsProxy, metricsUpstreamPort)
	}
	if showVersion {
		fmt.Println(version.Version)
		return nil
	}
	ctx := ctrl.SetupSignalHandler()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	managerOptions := ctrl.Options{Scheme: scheme, Cache: controllerCache(opts.ControllerNamespace), LeaderElection: true, LeaderElectionNamespace: opts.ControllerNamespace, LeaderElectionID: "cozyai-controller", HealthProbeBindAddress: "0", Metrics: metrics.Options{BindAddress: ":8082"}}
	if *certs != "" {
		managerOptions.WebhookServer = webhook.NewServer(webhook.Options{Port: 9443, CertDir: *certs})
	}
	mgr, err := ctrl.NewManager(cfg, managerOptions)
	if err != nil {
		return err
	}
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	opts.Management = direct
	opts.Resolver = &workload.SecretResolver{Management: direct, Scheme: scheme}
	opts.Admitter = &core.HTTPAdmitter{URL: meterURL, TokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"}
	opts.InventoryPool, err = openDatabase()
	if err != nil {
		return err
	}
	defer opts.InventoryPool.Close()
	// Each component adds its Setup here; keep this registration point shared.
	if *baoURL != "" {
		keys, err := contentlog.Open(context.Background(), *contentDB, *baoURL, *baoToken)
		if err != nil {
			return fmt.Errorf("open content key journal: %w", err)
		}
		defer keys.Pool.Close()
		opts.ContentKeys = keys
	}
	setups := []func(ctrl.Manager, core.Options) error{
		contentkeys.Setup,
		volume.Setup,
		training.Setup,
		setupAPIKeys,
		model.Setup,
		inference.Setup,
		sandbox.Setup,
		approval.Setup,
		gpupod.Setup,
		aisystem.Setup,
		bootstrap.Setup,
	}
	for _, setup := range setups {
		if err := setup(mgr, opts); err != nil {
			return err
		}
	}
	if *certs != "" {
		users := map[string]bool{}
		for _, s := range strings.Split(*trusted, ",") {
			if s = strings.TrimSpace(s); s != "" {
				users[s] = true
			}
		}
		mgr.GetWebhookServer().Register("/validate-gitops", telemetry.HTTP("gitops.admission", &admission.Webhook{Handler: &gitops.Validator{TrustedUsers: users}}))
	}
	if err := mgr.Add(&health.Server{Address: ":8081", Component: "controller"}); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// controllerCache confines the activation Lease informer to the namespace in
// which the chart grants lease permissions. An unscoped watch receives 403 and
// prevents the entire manager cache (including model controllers) from syncing.
func controllerCache(namespace string) cache.Options {
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&coordinationv1.Lease{}: {Namespaces: map[string]cache.Config{namespace: {}}},
	}}
}
