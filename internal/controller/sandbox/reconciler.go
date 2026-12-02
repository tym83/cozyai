// Package sandbox reconciles isolated agent-sandbox pools in workload clusters.
package sandbox

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Reconciler struct {
	DNSImage string
	client.Client
	Resolver workload.ClusterResolver
	Admitter core.Admitter
	Recorder record.EventRecorder
	Domain   string
}

func Setup(m ctrl.Manager, opts core.Options) error {
	r := &Reconciler{Client: m.GetClient(), Resolver: opts.Resolver, Admitter: opts.Admitter, Recorder: m.GetEventRecorderFor("sandbox"), Domain: opts.Domain, DNSImage: opts.SandboxDNSImage}
	return ctrl.NewControllerManagedBy(m).For(&api.SandboxPool{}).Complete(r)
}
func (r *Reconciler) condition(ctx context.Context, p *api.SandboxPool, ready bool, reason, message string) (ctrl.Result, error) {
	before := p.DeepCopy()
	p.Status.ObservedGeneration = p.Generation
	changed := core.SetCondition(&p.Status.Conditions, p.Generation, api.ConditionReady, ready, reason, message)
	if changed && r.Recorder != nil {
		typ := corev1.EventTypeNormal
		if !ready {
			typ = corev1.EventTypeWarning
		}
		r.Recorder.Event(p, typ, reason, message)
	}
	return ctrl.Result{RequeueAfter: 5 * time.Second}, r.Status().Patch(ctx, p, client.MergeFrom(before))
}
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var p api.SandboxPool
	if err := r.Get(ctx, req.NamespacedName, &p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cl, err := r.Resolver.Resolve(ctx, p.Namespace)
	if err != nil {
		return r.condition(ctx, &p, false, "NoWorkloadCluster", err.Error())
	}
	ns := cl.TenantNamespace
	if p.DeletionTimestamp != nil {
		if !controllerutil.ContainsFinalizer(&p, api.FinalizerWorkload) {
			return ctrl.Result{}, nil
		}
		remaining, err := cleanup(ctx, cl.Client, &p, ns, true)
		if err != nil {
			return ctrl.Result{}, err
		}
		if remaining {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		before := p.DeepCopy()
		controllerutil.RemoveFinalizer(&p, api.FinalizerWorkload)
		return ctrl.Result{}, r.Patch(ctx, &p, client.MergeFrom(before))
	}
	if !controllerutil.ContainsFinalizer(&p, api.FinalizerWorkload) {
		before := p.DeepCopy()
		controllerutil.AddFinalizer(&p, api.FinalizerWorkload)
		if err := r.Patch(ctx, &p, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	suspended, reason := core.Suspension(&p, p.Spec.Suspended)
	before := p.DeepCopy()
	core.SetSuspended(&p.Status.Conditions, p.Generation, suspended, reason)
	p.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: ns}
	if err := r.Status().Patch(ctx, &p, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, err
	}
	if suspended {
		if _, err := cleanup(ctx, cl.Client, &p, ns, false); err != nil {
			return ctrl.Result{}, err
		}
		return r.condition(ctx, &p, false, reason, "Sandboxes removed; suspension does not restore sessions")
	}
	if err := r.ensureWebhook(ctx, cl.Client, &p); err != nil {
		return r.condition(ctx, &p, false, "AdmissionWebhookUnavailable", err.Error())
	}
	// Install isolation before an agent-sandbox object can produce a pod.
	if err := core.Apply(ctx, cl.Client, RenderDeny(&p, ns)); err != nil {
		return ctrl.Result{}, err
	}
	fqdn, err := RenderFQDN(&p, ns, "ai."+r.Domain)
	if err != nil {
		return r.blocked(ctx, &p, cl, "InvalidEgress", err.Error())
	}
	if len(p.Spec.Egress.AllowedDomains) > 0 {
		ips, lookupErr := net.DefaultResolver.LookupIPAddr(ctx, "ai."+r.Domain)
		if lookupErr != nil || len(ips) == 0 {
			return r.blocked(ctx, &p, cl, "GatewayAddressUnavailable", "Cannot resolve gateway addresses for explicit deny")
		}
		deny, _, _ := unstructured.NestedSlice(fqdn.Object, "spec", "egressDeny")
		cidrs := []any{}
		for _, ip := range ips {
			suffix := "/128"
			if ip.IP.To4() != nil {
				suffix = "/32"
			}
			cidrs = append(cidrs, ip.IP.String()+suffix)
		}
		deny = append(deny, map[string]any{"toCIDR": cidrs})
		_ = unstructured.SetNestedSlice(fqdn.Object, deny, "spec", "egressDeny")
	}
	err = core.Apply(ctx, cl.Client, fqdn)
	if err != nil && !(len(p.Spec.Egress.AllowedDomains) == 0 && (meta.IsNoMatchError(err) || apierrors.IsNotFound(err))) {
		return r.blocked(ctx, &p, cl, "NetworkPolicyUnavailable", err.Error())
	}
	if p.Spec.Runtime == "gvisor" {
		if err := cl.Client.Get(ctx, client.ObjectKey{Name: "gvisor"}, &nodev1.RuntimeClass{}); err != nil {
			return r.blocked(ctx, &p, cl, "RuntimeUnavailable", err.Error())
		}
	}
	if err := expire(ctx, cl.Client, &p, ns); err != nil {
		return ctrl.Result{}, err
	}
	template := RenderTemplate(&p, ns)
	if err := configureDNS(ctx, cl.Client, &p, template, r.DNSImage); err != nil {
		return r.blocked(ctx, &p, cl, "DNSUnavailable", err.Error())
	}
	if err := core.Apply(ctx, cl.Client, template); err != nil {
		return r.condition(ctx, &p, false, "AgentSandboxUnavailable", err.Error())
	}
	var pods corev1.PodList
	if err := cl.Client.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{sb.PoolUID: string(p.UID)}); err != nil {
		return ctrl.Result{}, err
	}
	claims := sb.List("SandboxClaim")
	if err := cl.Client.List(ctx, claims, client.InNamespace(ns), client.MatchingLabels{sb.PoolUID: string(p.UID)}); err != nil {
		return ctrl.Result{}, err
	}
	sandboxes := sb.List("Sandbox")
	if err := cl.Client.List(ctx, sandboxes, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	for i := range sandboxes.Items {
		obj := &sandboxes.Items[i]
		uid, _, _ := unstructured.NestedString(obj.Object, "spec", "podTemplate", "metadata", "labels", sb.PoolUID)
		if uid != string(p.UID) {
			continue
		}
		product := "sandbox-warm"
		for _, owner := range obj.GetOwnerReferences() {
			if owner.Kind == "SandboxClaim" {
				product = "sandbox"
			}
		}
		old, _, _ := unstructured.NestedString(obj.Object, "spec", "podTemplate", "metadata", "labels", api.LabelProduct)
		if old != product {
			before := obj.DeepCopy()
			_ = unstructured.SetNestedField(obj.Object, product, "spec", "podTemplate", "metadata", "labels", api.LabelProduct)
			if err := cl.Client.Patch(ctx, obj, client.MergeFrom(before)); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		product := "sandbox-warm"
		if pod.Labels["agents.x-k8s.io/claim-uid"] != "" {
			product = "sandbox"
		}
		if pod.Labels[api.LabelProduct] != product {
			before := pod.DeepCopy()
			pod.Labels[api.LabelProduct] = product
			if err := cl.Client.Patch(ctx, pod, client.MergeFrom(before)); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	var warm int32
	for _, pod := range pods.Items {
		if pod.Labels[api.LabelProduct] == "sandbox-warm" && pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
			warm++
		}
	}
	var quotas corev1.ResourceQuotaList
	if err := cl.Client.List(ctx, &quotas, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	cpu, mem := sb.Resources(&p)
	if cpu == 0 {
		cpu = 1000
	}
	if mem == 0 {
		mem = 2 << 30
	}
	target := min(p.Spec.WarmPool.Size, warm+QuotaCapacity(quotas.Items, cpu, mem, max(0, p.Spec.WarmPool.Size-warm)))
	rate := p.Spec.WarmPool.ReplenishPerMinute
	if rate <= 0 {
		rate = 10
	}
	// Ramp desired capacity once per minute; persist the checkpoint remotely so
	// controller failover and repeated reconciles cannot accelerate the ramp.
	current := sb.Object("SandboxWarmPool", ns, sb.Name(&p))
	err = cl.Client.Get(ctx, client.ObjectKeyFromObject(current), current)
	old := int64(0)
	last := time.Time{}
	if err == nil {
		old, _, _ = unstructured.NestedInt64(current.Object, "spec", "replicas")
		last, _ = time.Parse(time.RFC3339, current.GetAnnotations()["ai.aenix.io/refill-at"])
	} else if !apierrors.IsNotFound(err) {
		return r.condition(ctx, &p, false, "AgentSandboxUnavailable", err.Error())
	}
	if time.Since(last) < time.Minute {
		target = min(target, int32(old))
	} else {
		target = min(target, int32(old)+rate)
		last = time.Now().UTC()
	}
	if r.Admitter == nil {
		return r.condition(ctx, &p, false, "AdmissionUnavailable", "Meter admission is required")
	}
	admission, err := r.Admitter.Admit(ctx, core.AdmissionRequest{Tenant: p.Namespace, Product: "sandbox-warm", CPUMillis: cpu, MemoryBytes: mem, CapacityClass: "on-demand"})
	if err != nil {
		return r.condition(ctx, &p, false, "AdmissionUnavailable", err.Error())
	}
	if !admission.Allowed {
		target = 0
	}
	pool := RenderWarmPool(&p, ns, target)
	pool.SetAnnotations(map[string]string{"ai.aenix.io/refill-at": last.Format(time.RFC3339)})
	if err := core.Apply(ctx, cl.Client, pool); err != nil {
		return r.condition(ctx, &p, false, "AgentSandboxUnavailable", err.Error())
	}
	before = p.DeepCopy()
	p.Status.Warm = warm
	p.Status.Active = int32(len(claims.Items))
	if err := r.Status().Patch(ctx, &p, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, err
	}
	if !admission.Allowed {
		return r.condition(ctx, &p, false, "AdmissionDenied", admission.Reason)
	}
	// Readiness means the safe template can accept claims; a warm deficit is
	// reported separately and does not prevent cold claims.
	return r.condition(ctx, &p, true, "Provisioned", fmt.Sprintf("warm target %d/%d; available %d", target, p.Spec.WarmPool.Size, warm))
}

func cleanup(ctx context.Context, c client.Client, p *api.SandboxPool, ns string, all bool) (bool, error) {
	// Remove the producer first, then claims and sandboxes. Keep policies until
	// every customer pod has disappeared, even while meter finalizers delay it.
	if err := core.DeleteIgnoreNotFound(ctx, c, sb.Object("SandboxWarmPool", ns, sb.Name(p))); err != nil {
		return false, err
	}
	remaining := 0
	for _, kind := range []string{"SandboxClaim"} {
		n, err := core.PruneList(ctx, c, sb.List(kind), ns, map[string]string{sb.PoolUID: string(p.UID)}, nil)
		if err != nil {
			return false, err
		}
		remaining += n
	}
	sandboxes := sb.List("Sandbox")
	if err := c.List(ctx, sandboxes, client.InNamespace(ns)); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	for i := range sandboxes.Items {
		obj := &sandboxes.Items[i]
		uid, _, _ := unstructured.NestedString(obj.Object, "spec", "podTemplate", "metadata", "labels", sb.PoolUID)
		if uid != string(p.UID) {
			continue
		}
		remaining++
		if err := core.DeleteIgnoreNotFound(ctx, c, obj); err != nil {
			return false, err
		}
	}
	n, err := core.PruneList(ctx, c, &corev1.PodList{}, ns, map[string]string{sb.PoolUID: string(p.UID)}, nil)
	if err != nil {
		return false, err
	}
	remaining += n
	if remaining > 0 {
		return true, nil
	}
	if all {
		if err := core.DeleteIgnoreNotFound(ctx, c, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sb.Name(p) + "-dns"}}); err != nil {
			return false, err
		}
		if err := core.DeleteIgnoreNotFound(ctx, c, sb.Object("SandboxTemplate", ns, sb.Name(p))); err != nil {
			return false, err
		}
		if err := core.DeleteIgnoreNotFound(ctx, c, RenderDeny(p, ns)); err != nil {
			return false, err
		}
		f, _ := RenderFQDN(p, ns, "")
		if f != nil {
			if err := core.DeleteIgnoreNotFound(ctx, c, f); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}
func expire(ctx context.Context, c client.Client, p *api.SandboxPool, ns string) error {
	claims := sb.List("SandboxClaim")
	if err := c.List(ctx, claims, client.InNamespace(ns), client.MatchingLabels{sb.PoolUID: string(p.UID)}); err != nil {
		return err
	}
	for i := range claims.Items {
		claim := &claims.Items[i]
		a := claim.GetAnnotations()
		expiry, e := time.Parse(time.RFC3339, a[sb.ExpiresAt])
		last, e2 := time.Parse(time.RFC3339Nano, a[sb.LastActivity])
		idle, e3 := strconv.ParseInt(a[sb.IdleSeconds], 10, 64)
		if e != nil || e2 != nil || e3 != nil || time.Now().After(expiry) || time.Since(last) > time.Duration(idle)*time.Second {
			uid, rv := claim.GetUID(), claim.GetResourceVersion()
			if err := c.Delete(ctx, claim, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return err
			}
		}
	}
	return nil
}

// blocked revokes readiness before stopping workloads whose isolation cannot
// be enforced after a configuration change. Policies remain until pods vanish.
func (r *Reconciler) blocked(ctx context.Context, p *api.SandboxPool, cl *workload.Cluster, reason, message string) (ctrl.Result, error) {
	result, err := r.condition(ctx, p, false, reason, message)
	if err != nil {
		return result, err
	}
	_, err = cleanup(ctx, cl.Client, p, cl.TenantNamespace, false)
	return result, err
}
