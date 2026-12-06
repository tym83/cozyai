// Package workload maps a tenant namespace on the management cluster to the
// workload cluster where its customer code runs (DESIGN §3.2): the tenant's
// ComputePlane in the GPU cloud, or an AEP application cluster in the
// enterprise edition. Customer code never runs on the management cluster, so
// every reconciler that creates pods goes through a ClusterResolver.
package workload

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/tym83/cozyai/internal/security"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Kind is the kind of workload cluster.
type Kind string

const (
	KindComputePlane Kind = "ComputePlane"
	KindAppCluster   Kind = "AppCluster"
)

// Defaults of the Cozystack and AEP kubeconfig Secrets.
const (
	ComputePlaneSecretName = "computeplane-cluster-admin-kubeconfig"
	AppClusterSecretName   = "kubernetes-apps-admin-kubeconfig"
	KubeconfigKey          = "super-admin.svc"
)

// ErrNoWorkloadCluster means the tenant has no workload cluster (yet). The
// caller reports it in a condition and requeues; it must never fall back to
// the management cluster.
var ErrNoWorkloadCluster = errors.New("tenant has no workload cluster")

// Cluster is a resolved workload cluster.
type Cluster struct {
	// Name identifies the cluster in status, usage intervals and metrics:
	// "<tenant namespace>/<secret name>".
	Name string
	Kind Kind
	// TenantNamespace is the namespace on the management cluster.
	TenantNamespace string
	Config          *rest.Config
	Client          client.Client
}

// ClusterResolver resolves the workload cluster of a tenant namespace.
// Implementations cache clients and must be safe for concurrent use.
type ClusterResolver interface {
	Resolve(ctx context.Context, tenantNamespace string) (*Cluster, error)
}

// Source is one place to look for a kubeconfig Secret in the tenant
// namespace. Sources are tried in order; the first Secret found wins.
type Source struct {
	Kind       Kind
	SecretName string
	Key        string
}

// DefaultSources looks for a ComputePlane first, then for an AEP app
// cluster.
func DefaultSources() []Source {
	return []Source{
		{Kind: KindComputePlane, SecretName: ComputePlaneSecretName, Key: KubeconfigKey},
		{Kind: KindAppCluster, SecretName: AppClusterSecretName, Key: KubeconfigKey},
	}
}

// NewClientFunc builds a client for a workload cluster.
type NewClientFunc func(cfg *rest.Config) (client.Client, error)

// SecretResolver reads kubeconfig Secrets from the management cluster. A
// client is cached per Secret and rebuilt when the Secret's resourceVersion
// changes (credential rotation).
type SecretResolver struct {
	Management client.Reader
	Sources    []Source
	Scheme     *runtime.Scheme
	// NewClient defaults to client.New with Scheme.
	NewClient NewClientFunc

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	resourceVersion string
	cluster         *Cluster
}

// Resolve implements ClusterResolver.
func (r *SecretResolver) Resolve(ctx context.Context, ns string) (*Cluster, error) {
	sources := r.Sources
	if len(sources) == 0 {
		sources = DefaultSources()
	}
	for _, src := range sources {
		var s corev1.Secret
		err := r.Management.Get(ctx, types.NamespacedName{Namespace: ns, Name: src.SecretName}, &s)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s/%s: %w", ns, src.SecretName, err)
		}
		return r.fromSecret(ns, src, &s)
	}
	return nil, fmt.Errorf("%w: %s", ErrNoWorkloadCluster, ns)
}

func (r *SecretResolver) fromSecret(ns string, src Source, s *corev1.Secret) (*Cluster, error) {
	name := ns + "/" + src.SecretName
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.cache[name]; ok && c.resourceVersion == s.ResourceVersion {
		return c.cluster, nil
	}
	data, ok := s.Data[src.Key]
	if !ok || len(data) == 0 {
		return nil, fmt.Errorf("secret %s has no key %q", name, src.Key)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig in %s: %w", name, err)
	}
	newClient := r.NewClient
	if newClient == nil {
		newClient = func(cfg *rest.Config) (client.Client, error) {
			return client.New(cfg, client.Options{Scheme: r.Scheme})
		}
	}
	cl, err := newClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("client for %s: %w", name, err)
	}
	c := &Cluster{Name: name, Kind: src.Kind, TenantNamespace: ns, Config: cfg, Client: cl}
	if r.cache == nil {
		r.cache = map[string]cached{}
	}
	r.cache[name] = cached{resourceVersion: s.ResourceVersion, cluster: c}
	return c, nil
}

// Fake is a ClusterResolver for tests: it maps tenant namespaces to given
// clients (typically controller-runtime fake clients).
type Fake struct {
	mu       sync.Mutex
	clusters map[string]*Cluster
}

// NewFake returns an empty Fake.
func NewFake() *Fake { return &Fake{clusters: map[string]*Cluster{}} }

// Add registers a workload cluster for a tenant namespace.
func (f *Fake) Add(tenantNamespace string, kind Kind, c client.Client) *Cluster {
	f.mu.Lock()
	defer f.mu.Unlock()
	cl := &Cluster{Name: tenantNamespace + "/fake", Kind: kind, TenantNamespace: tenantNamespace, Config: &rest.Config{Host: "https://fake.invalid"}, Client: c}
	f.clusters[tenantNamespace] = cl
	return cl
}

// Resolve implements ClusterResolver.
func (f *Fake) Resolve(_ context.Context, ns string) (*Cluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.clusters[ns]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNoWorkloadCluster, ns)
}

var (
	_ ClusterResolver = (*SecretResolver)(nil)
	_ ClusterResolver = (*Fake)(nil)
)
