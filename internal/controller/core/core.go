// Package core holds what every platform reconciler shares: the options
// common to all of them, server-side apply into workload clusters with the
// controller's field manager, the platform labels, conditions and the
// suspension rule of docs/contracts.md.
package core

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/security"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	"github.com/tym83/cozyai/internal/workload"
)

// Defaults shared by the reconcilers.
const (
	DefaultControllerNamespace = "cozy-ai"
	DefaultProviderNamespace   = "tenant-aiprov"
	// RequeueNoCluster is how often a reconciler retries an object whose
	// tenant has no workload cluster yet.
	RequeueNoCluster = time.Minute
)

// Options are the settings every reconciler needs.
type Options struct {
	// VLLMCPUKVCacheGiB overrides CPU KV cache sizing; zero retains the runtime default.
	VLLMCPUKVCacheGiB uint
	// InventoryPool is the shared controller database pool for attribution reads.
	InventoryPool *pgxpool.Pool
	// ContentKeys is enabled only when the AISystem CRD and transit are installed.
	ContentKeys interface {
		Destroy(context.Context, string) error
	}
	WorkloadTelemetrySecret string
	WorkloadTelemetryCIDRs  []string
	// Management bypasses the manager cache for provider workloads whose RBAC
	// is namespaced; a cluster-wide informer would require broader permissions.
	Management               client.Client
	WorkloadIngressClass     string
	WorkloadIngressIssuer    string
	WorkloadIngressNamespace string

	MonitoringNamespace string
	ModelBucketCIDRs    []string
	ModelBucketPort     int32
	DNSNamespace        string
	ServiceMonitors     bool
	// ValkeyURL configures shared endpoint drain counters.
	ValkeyURL string
	// AutoApproveModels applies only to tenant-owned models without executable code.
	AutoApproveModels bool
	// ModelBucket is the destination bucket shared by acquisition and serving.
	ModelBucket         string
	ModelBucketEndpoint string
	ModelBucketSecret   string
	HFEndpoint          string
	// GPUPod exposure settings apply to workload clusters only.
	GPUPodProxyDomain   string
	GPUPodHostTemplate  string
	GPUPodIngressClass  string
	GPUPodTLSSecret     string
	GPUPodClusterIssuer string
	GPUPodSSHAddress    string
	GPUPodTCPDomain     string
	GPUPodTCPPort       int
	// SandboxDNSImage is the digest-pinned CoreDNS sidecar image.
	SandboxDNSImage string
	// Resolver never falls back to the management cluster for tenant workloads.
	Resolver workload.ClusterResolver
	// Images contains digest-pinned runtime and helper images.
	Images Images
	// Admitter checks the meter before starting billable workloads.
	Admitter Admitter
	// ControllerNamespace is where the platform runs (leases, gateway).
	ControllerNamespace string
	// ProviderNamespace is the provider tenant. Its models and public
	// endpoints run on the management cluster in this namespace (§3.2).
	ProviderNamespace string
	// Domain is the platform domain; the public API is https://ai.<Domain>.
	Domain string
}

// Images are supplied by the platform chart, including disconnected mirrors.
type Images struct {
	RedTeam      string
	Evaluation   string
	BackendProxy string
	Downloader   string
	VLLMGPU      string
	VLLMCPU      string
	Triton       string
}

// WithDefaults fills empty fields.
func (o Options) WithDefaults() Options {
	if o.ModelBucketPort == 0 {
		o.ModelBucketPort = 443
	}
	if o.DNSNamespace == "" {
		o.DNSNamespace = "kube-system"
	}
	if o.ControllerNamespace == "" {
		o.ControllerNamespace = DefaultControllerNamespace
	}
	if o.ProviderNamespace == "" {
		o.ProviderNamespace = DefaultProviderNamespace
	}
	return o
}

// Labels returns the labels the controller sets on every workload object
// (docs/contracts.md section 3).
func Labels(tenant string, product usage.Product, extra map[string]string) map[string]string {
	l := map[string]string{
		api.LabelManaged: "true",
		api.LabelTenant:  tenant,
	}
	if product != "" {
		l[api.LabelProduct] = string(product)
	}
	maps.Copy(l, extra)
	return l
}

// Selector returns the labels that select the objects of one owner.
func Selector(tenant string, extra map[string]string) map[string]string {
	l := map[string]string{api.LabelManaged: "true", api.LabelTenant: tenant}
	maps.Copy(l, extra)
	return l
}

// Apply server-side applies obj with the controller's field manager and
// forced ownership: everything the controller creates in a workload cluster
// is derived, so manual edits are overwritten (§3.7, rule 7). Typed objects
// are converted with the client's scheme; unstructured objects must carry
// apiVersion and kind.
func Apply(ctx context.Context, c client.Client, obj client.Object) error {
	u, err := ToUnstructured(c.Scheme(), obj)
	if err != nil {
		return err
	}
	policy := security.WorkloadPolicyFromEnv()
	hasPods, err := policy.Mutate(u)
	if err != nil {
		return fmt.Errorf("apply security policy: %w", err)
	}
	if hasPods {
		if err := PrepareWorkloadNamespace(ctx, c, u.GetNamespace()); err != nil {
			return err
		}
	}
	u.SetManagedFields(nil)
	u.SetResourceVersion("")
	if err := c.Patch(ctx, u, client.Apply, client.FieldOwner(api.FieldManagerController), client.ForceOwnership); err != nil { //nolint:staticcheck // client.Apply with unstructured objects works with every object kind, including CRDs without generated apply configurations.
		return fmt.Errorf("apply %s %s/%s: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
	}
	return nil
}

// ToUnstructured converts obj and sets its apiVersion and kind.
func ToUnstructured(scheme *runtime.Scheme, obj client.Object) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		if u.GetKind() == "" || u.GetAPIVersion() == "" {
			return nil, errors.New("unstructured object without apiVersion and kind")
		}
		return u.DeepCopy(), nil
	}
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return nil, err
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetGroupVersionKind(gvk)
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	return u, nil
}

// Object returns an unstructured object of the given kind, for kinds the
// controller does not import types for (Kueue, Flux, agent-sandbox,
// Prometheus Operator, Cilium).
func Object(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// DeleteIgnoreNotFound deletes obj in the background and ignores absence.
func DeleteIgnoreNotFound(ctx context.Context, c client.Client, obj client.Object) error {
	err := c.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	return err
}

// PruneList deletes every object of list's kind in namespace that matches
// selector and whose name is not in keep. It returns how many objects
// remain to be deleted (still terminating or just deleted).
func PruneList(ctx context.Context, c client.Client, list client.ObjectList, namespace string, selector map[string]string, keep map[string]bool) (int, error) {
	opts := []client.ListOption{client.MatchingLabels(selector)}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := c.List(ctx, list, opts...); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, it := range items {
		o, ok := it.(client.Object)
		if !ok || keep[o.GetName()] {
			continue
		}
		n++
		if o.GetDeletionTimestamp() != nil {
			continue
		}
		if err := DeleteIgnoreNotFound(ctx, c, o); err != nil {
			return n, err
		}
	}
	return n, nil
}

// SetCondition sets a condition with the object's generation.
func SetCondition(conds *[]metav1.Condition, generation int64, typ string, ok bool, reason, message string) bool {
	st := metav1.ConditionFalse
	if ok {
		st = metav1.ConditionTrue
	}
	return meta.SetStatusCondition(conds, metav1.Condition{Type: typ, Status: st, Reason: reason, Message: message, ObservedGeneration: generation})
}

// Suspension reports whether an object is suspended and why: by the user
// through spec.suspended, or by a UsagePolicy through the meter's
// annotation. The controller treats both the same way.
func Suspension(obj metav1.Object, specSuspended bool) (bool, string) {
	if v := obj.GetAnnotations()[api.AnnotationUsageSuspended]; v != "" {
		return true, api.ReasonUsagePolicy
	}
	if specSuspended {
		return true, api.ReasonUserRequested
	}
	return false, ""
}

// SetSuspended writes the Suspended condition.
func SetSuspended(conds *[]metav1.Condition, generation int64, suspended bool, reason string) {
	if suspended {
		SetCondition(conds, generation, api.ConditionSuspended, true, reason, "workload stopped")
		return
	}
	SetCondition(conds, generation, api.ConditionSuspended, false, "Active", "")
}

// Resolver resolves where a tenant's workloads run. The provider tenant
// runs on the management cluster in its own namespace; every other tenant
// goes through the workload cluster resolver and never falls back.
type Resolver struct {
	Workload          workload.ClusterResolver
	Management        client.Client
	ProviderNamespace string
}

// Resolve returns the cluster of a tenant namespace.
func (r *Resolver) Resolve(ctx context.Context, tenant string) (*workload.Cluster, error) {
	if tenant != "" && tenant == r.ProviderNamespace && r.Management != nil {
		return &workload.Cluster{Name: "management", TenantNamespace: tenant, Client: r.Management}, nil
	}
	return r.Workload.Resolve(ctx, tenant)
}

// IsNoCluster reports whether err means the tenant has no workload cluster.
func IsNoCluster(err error) bool { return errors.Is(err, workload.ErrNoWorkloadCluster) }

// EnsureNamespace applies the namespace that holds a tenant's objects in
// its workload cluster. The namespace has the tenant namespace's name and
// carries the managed label, so Kueue and the meter agent pick it up. The
// provider namespace on the management cluster is never applied.
func EnsureNamespace(ctx context.Context, cl *workload.Cluster) (string, error) {
	ns := cl.TenantNamespace
	if cl.Name == "management" {
		return ns, nil
	}
	obj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{
		api.LabelManaged: "true",
		api.LabelTenant:  cl.TenantNamespace,
		// Customer code: restricted by default, sandboxes and pods opt out
		// per pod only where the template needs it.
		"pod-security.kubernetes.io/enforce": "baseline",
	}}}
	return ns, Apply(ctx, cl.Client, obj)
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T { return &v }

// PrepareWorkloadNamespace projects corporate trust for directly applied Pods and
// platform charts installed remotely by Flux.
func PrepareWorkloadNamespace(ctx context.Context, c client.Client, namespace string) error {
	policy := security.WorkloadPolicyFromEnv()
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("apply security policy: %w", err)
	}
	if policy.PrivateOnly {
		if err := Apply(ctx, c, policy.EgressPolicy(namespace)); err != nil {
			return err
		}
	}
	if policy.BundleFile != "" {
		bundle, err := os.ReadFile(policy.BundleFile)
		if err != nil {
			return fmt.Errorf("read corporate CA bundle: %w", err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(bundle) {
			return errors.New("corporate CA bundle contains no certificates")
		}
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cozyai-corporate-ca", Namespace: namespace, Labels: map[string]string{api.LabelManaged: "true"}}, Data: map[string]string{"ca-bundle.crt": string(bundle)}}
		if err := Apply(ctx, c, cm); err != nil {
			return err
		}
	}
	return nil
}
