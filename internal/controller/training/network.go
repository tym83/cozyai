package training

import (
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"net"
)

// NetworkPolicy allows the training gang, DNS and the configured object-store
// ranges. RDMA secondary-network isolation additionally belongs to the fabric.
func NetworkPolicy(j *api.AITrainingJob, ns string, opts core.Options) (*networkingv1.NetworkPolicy, error) {
	if len(opts.ModelBucketCIDRs) == 0 {
		return nil, fmt.Errorf("object-store CIDRs required for training egress")
	}
	selector := metav1.LabelSelector{MatchLabels: map[string]string{"ai.aenix.io/training-uid": string(j.UID)}}
	peer := networkingv1.NetworkPolicyPeer{PodSelector: &selector}
	peers := []networkingv1.NetworkPolicyPeer{}
	for _, cidr := range opts.ModelBucketCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return nil, fmt.Errorf("invalid object-store CIDR")
		}
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	port := opts.ModelBucketPort
	if port == 0 {
		port = 443
	}
	dns := opts.DNSNamespace
	if dns == "" {
		dns = "kube-system"
	}
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: Name(j), Namespace: ns, Labels: labels(j)}, Spec: networkingv1.NetworkPolicySpec{PodSelector: selector, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{peer}}},
		Egress:  []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{peer}}, {To: peers, Ports: []networkingv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(port))}}}, {To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": dns}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}}}}, Ports: []networkingv1.NetworkPolicyPort{{Protocol: core.Ptr(corev1.ProtocolUDP), Port: core.Ptr(intstr.FromInt32(53))}, {Protocol: core.Ptr(corev1.ProtocolTCP), Port: core.Ptr(intstr.FromInt32(53))}}}},
	}}, nil
}
