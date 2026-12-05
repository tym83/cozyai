package inference

import (
	"errors"
	"fmt"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
)

// ConfigureEgress grants only explicit destination addresses. Resolving the
// endpoint hostname here would silently widen permissions after DNS changes;
// operators instead declare the bucket's fixed egress CIDRs in platform values.
func ConfigureEgress(policy *networkingv1.NetworkPolicy, opts core.Options) error {
	if opts.ModelBucketPort < 1 || opts.ModelBucketPort > 65535 {
		return errors.New("invalid model bucket port")
	}
	var destinations []networkingv1.NetworkPolicyPeer
	for _, cidr := range opts.ModelBucketCIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || prefix.Bits() == 0 {
			return fmt.Errorf("model bucket CIDR must be explicit: %q", cidr)
		}
		destinations = append(destinations, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: prefix.Masked().String()}})
	}
	if len(destinations) == 0 {
		return errors.New("model bucket egress CIDRs are required")
	}
	policy.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: destinations, Ports: []networkingv1.NetworkPolicyPort{{Protocol: core.Ptr(corev1.ProtocolTCP), Port: core.Ptr(intstr.FromInt32(opts.ModelBucketPort))}}}}

	if opts.WorkloadTelemetrySecret != "" {
		if len(opts.WorkloadTelemetryCIDRs) == 0 {
			return errors.New("telemetry egress CIDRs are required when workload telemetry is enabled")
		}
		var peers []networkingv1.NetworkPolicyPeer
		for _, cidr := range opts.WorkloadTelemetryCIDRs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || prefix.Bits() == 0 {
				return fmt.Errorf("telemetry CIDR must be explicit: %q", cidr)
			}
			peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: prefix.Masked().String()}})
		}
		policy.Spec.Egress = append(policy.Spec.Egress, networkingv1.NetworkPolicyEgressRule{To: peers, Ports: []networkingv1.NetworkPolicyPort{{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(443))}}})
	}
	if opts.DNSNamespace != "" {
		policy.Spec.Egress = append(policy.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": opts.DNSNamespace}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}}}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: core.Ptr(corev1.ProtocolUDP), Port: core.Ptr(intstr.FromInt32(53))}, {Protocol: core.Ptr(corev1.ProtocolTCP), Port: core.Ptr(intstr.FromInt32(53))}},
		})
	}
	if opts.ServiceMonitors && opts.MonitoringNamespace != "" {
		policy.Spec.Ingress = append(policy.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": opts.MonitoringNamespace}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}}}}, Ports: []networkingv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(8085))}}})
	}
	return nil
}

func ServiceMonitor(e *api.InferenceEndpoint, namespace, revision string) *unstructured.Unstructured {
	name := RevisionName(e, revision)
	monitor := core.Object(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}, namespace, name)
	monitor.SetLabels(map[string]string{api.LabelManaged: "true", api.LabelTenant: e.Namespace, api.LabelEndpoint: e.Name})
	monitor.Object["spec"] = map[string]any{
		"selector":          map[string]any{"matchLabels": map[string]any{"ai.aenix.io/revision-id": name}},
		"namespaceSelector": map[string]any{"matchNames": []any{namespace}},
		"endpoints":         []any{map[string]any{"port": "metrics", "path": "/metrics", "interval": "30s"}},
	}
	return monitor
}
