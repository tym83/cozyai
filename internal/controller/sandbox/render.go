package sandbox

import (
	"fmt"
	"net"
	"strings"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	"github.com/tym83/cozyai/internal/usage"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

func labels(p *api.SandboxPool) map[string]string {
	return core.Labels(p.Namespace, usage.ProductSandboxWarm, map[string]string{api.LabelSandboxPool: p.Name, sb.PoolUID: string(p.UID)})
}

// RenderTemplate disables credentials and privilege escalation in customer code.
func RenderTemplate(p *api.SandboxPool, ns string) *unstructured.Unstructured {
	u := sb.Object("SandboxTemplate", ns, sb.Name(p))
	u.SetLabels(labels(p))
	cpu, mem := p.Spec.Resources.CPU.String(), p.Spec.Resources.Memory.String()
	if p.Spec.Resources.CPU.IsZero() {
		cpu = "1"
	}
	if p.Spec.Resources.Memory.IsZero() {
		mem = "2Gi"
	}
	l := labels(p)
	l[api.LabelBillable] = "true"
	lm := map[string]any{}
	for k, v := range l {
		lm[k] = v
	}
	spec := map[string]any{
		"automountServiceAccountToken": false,
		"securityContext":              map[string]any{"runAsNonRoot": true, "runAsUser": int64(1000), "runAsGroup": int64(1000), "fsGroup": int64(1000), "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers": []any{map[string]any{"name": "sandbox", "image": p.Spec.Image,
			"resources":       map[string]any{"requests": map[string]any{"cpu": cpu, "memory": mem}, "limits": map[string]any{"cpu": cpu, "memory": mem}},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}}},
			"volumeMounts":    []any{map[string]any{"name": "workspace", "mountPath": "/workspace"}}}},
		"volumes": []any{map[string]any{"name": "workspace", "emptyDir": map[string]any{}}},
	}
	if p.Spec.Runtime == "gvisor" {
		spec["runtimeClassName"] = "gvisor"
	}
	u.Object["spec"] = map[string]any{"networkPolicyManagement": "Unmanaged", "service": false, "podTemplate": map[string]any{"metadata": map[string]any{"labels": lm}, "spec": spec}}
	return u
}
func RenderWarmPool(p *api.SandboxPool, ns string, replicas int32) *unstructured.Unstructured {
	u := sb.Object("SandboxWarmPool", ns, sb.Name(p))
	u.SetLabels(labels(p))
	u.Object["spec"] = map[string]any{"replicas": int64(replicas), "sandboxTemplateRef": map[string]any{"name": sb.Name(p)}}
	return u
}
func RenderDeny(p *api.SandboxPool, ns string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: sb.Name(p), Namespace: ns, Labels: labels(p)}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{sb.PoolUID: string(p.UID)}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}}}
}

// RenderFQDN uses explicit denies, which override every allow rule, including
// DNS rebinding into private networks and broad policies installed by tenants.
func RenderFQDN(p *api.SandboxPool, ns, gatewayDomain string) (*unstructured.Unstructured, error) {
	u := core.Object(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}, ns, sb.Name(p))
	u.SetLabels(labels(p))
	fqdns := []any{}
	dns := []any{}
	for _, domain := range p.Spec.Egress.AllowedDomains {
		d := strings.ToLower(strings.TrimSuffix(domain, "."))
		base := strings.TrimPrefix(d, "*.")
		if net.ParseIP(base) != nil || len(validation.IsDNS1123Subdomain(base)) != 0 || !strings.Contains(base, ".") || strings.HasSuffix(base, ".local") || strings.HasSuffix(base, ".internal") || base == gatewayDomain || (gatewayDomain != "" && strings.HasSuffix(gatewayDomain, "."+base)) {
			return nil, fmt.Errorf("unsafe allowed domain %q", domain)
		}
		key := "matchName"
		if strings.HasPrefix(d, "*.") {
			key = "matchPattern"
		}
		fqdns = append(fqdns, map[string]any{key: d})
		dns = append(dns, map[string]any{key: d})
	}
	egress := []any{}
	if len(fqdns) > 0 {
		egress = append(egress, map[string]any{"toFQDNs": fqdns, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "443", "protocol": "TCP"}, map[string]any{"port": "80", "protocol": "TCP"}}}}})
		egress = append(egress, map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}}}, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}}, "rules": map[string]any{"dns": dns}}}})
	}
	// DNS endpoints are deliberately excluded from endpoint denies. Other pods,
	// the API server, node addresses and private/metadata CIDRs remain blocked.
	u.Object["spec"] = map[string]any{"endpointSelector": map[string]any{"matchLabels": map[string]any{sb.PoolUID: string(p.UID)}}, "ingress": []any{}, "egress": egress,
		"egressDeny": []any{
			map[string]any{"toEntities": []any{"kube-apiserver", "host", "remote-node"}},
			map[string]any{"toEndpoints": []any{map[string]any{"matchExpressions": []any{map[string]any{"key": "k8s:k8s-app", "operator": "NotIn", "values": []any{"kube-dns"}}}}}},
			map[string]any{"toCIDR": []any{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8", "169.254.0.0/16", "100.64.0.0/10", "::1/128", "fc00::/7", "fe80::/10"}},
		}}
	return u, nil
}

// QuotaCapacity accounts for all workloads, not just this pool. Kubernetes
// ResourceQuota remains the atomic enforcement point when pools race.
func QuotaCapacity(quotas []corev1.ResourceQuota, cpuMillis, memoryBytes int64, desired int32) int32 {
	return warmCapacity(quotas, cpuMillis, memoryBytes, desired, 0)
}

// warmCapacity credits existing warm pods so a reduced quota also shrinks
// reserve capacity, while active and unrelated workloads retain their usage.
func warmCapacity(quotas []corev1.ResourceQuota, cpuMillis, memoryBytes int64, desired, warm int32) int32 {
	n := int64(desired)
	for _, q := range quotas {
		// Scoped quotas cannot safely be evaluated without the admission plugin.
		if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			continue
		}
		for key, hard := range q.Spec.Hard {
			cost := int64(0)
			switch key {
			case "pods", "count/pods":
				cost = 1
			case "cpu", "requests.cpu", "limits.cpu":
				cost = cpuMillis
			case "memory", "requests.memory", "limits.memory":
				cost = memoryBytes
			default:
				continue
			}
			used, ok := q.Status.Used[key]
			if !ok {
				return 0
			}
			left := hard.Value() - used.Value()
			if strings.HasSuffix(string(key), "cpu") {
				left = hard.MilliValue() - used.MilliValue()
			}
			left += int64(warm) * cost
			if cost > 0 && left/cost < n {
				n = left / cost
			}
		}
	}
	if n < 0 {
		return 0
	}
	return int32(n)
}
