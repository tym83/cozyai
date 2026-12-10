// Command pod-access runs the provider's shared TCP, SSH and browser terminals.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/security"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	platformhealth "github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/podaccess"
	"github.com/tym83/cozyai/internal/telemetry"
	"github.com/tym83/cozyai/internal/workload"
)

func main() {
	security.Startup()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var origin, domain, hostFile, certFile, keyFile, audience, tcpAddress string
	var max int
	var duration time.Duration
	flag.StringVar(&origin, "public-origin", "", "Exact HTTPS browser origin, e.g. https://pods.example.org")
	flag.StringVar(&tcpAddress, "tcp-address", ":8443", "TCP listener address; empty disables TCP while retaining SSH and web access")
	flag.StringVar(&domain, "tcp-domain", "", "Wildcard TLS/SNI domain, e.g. tcp.example.org")
	flag.StringVar(&hostFile, "ssh-host-key", "/etc/pod-access/ssh/key", "Persistent SSH host private key")
	flag.StringVar(&certFile, "tls-cert", "/etc/pod-access/tls/tls.crt", "Wildcard TCP TLS certificate")
	flag.StringVar(&keyFile, "tls-key", "/etc/pod-access/tls/tls.key", "Wildcard TCP TLS private key")
	flag.StringVar(&audience, "token-audience", "", "TokenReview audience (empty uses management API default)")
	flag.IntVar(&max, "max-sessions", 128, "Concurrent sessions per replica")
	flag.DurationVar(&duration, "max-duration", time.Hour, "Maximum session lifetime")
	flag.Parse()
	shutdown, telemetryErr := telemetry.Start("pod-access")
	if telemetryErr != nil {
		return fmt.Errorf("start telemetry: %w", telemetryErr)
	}
	defer shutdown()
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("public-origin must be an HTTPS origin without path or credentials")
	}
	if max < 1 || duration <= 0 {
		return errors.New("positive max-sessions and max-duration are required")
	}
	raw, err := os.ReadFile(hostFile)
	if err != nil {
		return err
	}
	host, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return err
	}
	host, err = security.SSHHostSigner(host)
	if err != nil {
		return fmt.Errorf("apply security policy: %w", err)
	}
	tlsCfg, err := tcpConfig(tcpAddress, domain, certFile, keyFile)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return err
	}
	mgmt, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	identity := &podaccess.KubernetesIdentity{Client: kube}
	if audience != "" {
		identity.Audiences = strings.Split(audience, ",")
	}
	s := &podaccess.Server{Targets: &podaccess.KubernetesTargets{Management: mgmt, Resolver: &workload.SecretResolver{Management: mgmt, Scheme: scheme}}, Identity: identity, Executor: podaccess.KubernetesStreams{}, Forwarder: podaccess.KubernetesStreams{}, Audit: &podaccess.JSONAudit{Writer: os.Stdout}, PublicOrigin: origin, TCPDomain: domain, Slots: make(chan struct{}, max), MaxDuration: duration}
	ctx := ctrl.SetupSignalHandler()
	group, ctx := errgroup.WithContext(ctx)
	sshListener, err := net.Listen("tcp", ":2222")
	if err != nil {
		return err
	}
	defer sshListener.Close()
	group.Go(func() error { return s.ServeSSH(ctx, sshListener, host) })
	if tlsCfg != nil {
		tcpListener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", tcpAddress)
		if err != nil {
			return fmt.Errorf("listen for TCP access: %w", err)
		}
		defer tcpListener.Close()
		group.Go(func() error { return s.ServeTCP(ctx, tcpListener, tlsCfg) })
	}

	health := http.NewServeMux()
	health.Handle("/metrics", promhttp.Handler())
	health.HandleFunc("/healthz", platformhealth.Identity("pod-access"))
	health.HandleFunc("/readyz", platformhealth.Identity("pod-access"))
	for addr, handler := range map[string]http.Handler{":8080": s.Handler(), ":8081": health} {
		srv := &http.Server{Addr: addr, Handler: telemetry.HTTP("pod-access.http", handler), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 32768, BaseContext: func(net.Listener) context.Context { return ctx }}
		group.Go(func() error {
			stop := context.AfterFunc(ctx, func() {
				shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdown)
			})
			defer stop()
			err := srv.ListenAndServe()
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		})
	}
	return group.Wait()
}

// tcpConfig keeps an unconfigured TCP gateway from preventing SSH/web service.
// When enabled, TCP still requires a valid domain and certificate at startup.
func tcpConfig(address, domain, certFile, keyFile string) (*tls.Config, error) {
	if address == "" {
		return nil, nil
	}
	if len(validation.IsDNS1123Subdomain(domain)) != 0 {
		return nil, errors.New("valid tcp-domain is required when TCP is enabled")
	}
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return nil, fmt.Errorf("load TCP certificate: %w", err)
	}
	cfg := security.TLSConfig()
	cfg.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("reload TCP certificate: %w", err)
		}
		return &cert, nil
	}
	return cfg, nil
}
