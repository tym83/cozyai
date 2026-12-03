package sandbox

import (
	"context"
	"fmt"
	"strings"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// configureDNS gives each sandbox its own loopback-only resolver. Its upstream
// queries are still restricted by Cilium's per-endpoint DNS proxy allow-list.
func configureDNS(ctx context.Context, c client.Client, p *api.SandboxPool, template *unstructured.Unstructured, image string) error {
	if len(p.Spec.Egress.AllowedDomains) == 0 {
		_ = unstructured.SetNestedField(template.Object, "None", "spec", "podTemplate", "spec", "dnsPolicy")
		return unstructured.SetNestedMap(template.Object, map[string]any{"nameservers": []any{"127.0.0.1"}}, "spec", "podTemplate", "spec", "dnsConfig")
	}
	if !strings.Contains(image, "@sha256:") {
		return fmt.Errorf("digest-pinned --sandbox-dns-image is required for domain egress")
	}
	var dns corev1.Service
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "kube-dns"}, &dns); err != nil {
		return err
	}
	if dns.Spec.ClusterIP == "" || dns.Spec.ClusterIP == "None" {
		return fmt.Errorf("kube-dns must have a cluster IP")
	}
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: sb.Name(p) + "-dns", Namespace: template.GetNamespace(), Labels: labels(p)}, Data: map[string]string{"Corefile": fmt.Sprintf(".:53 {\n bind 127.0.0.1\n forward . %s\n cache 30\n errors\n}\n", dns.Spec.ClusterIP)}}
	if err := core.Apply(ctx, c, config); err != nil {
		return err
	}
	_ = unstructured.SetNestedField(template.Object, "None", "spec", "podTemplate", "spec", "dnsPolicy")
	_ = unstructured.SetNestedMap(template.Object, map[string]any{"nameservers": []any{"127.0.0.1"}}, "spec", "podTemplate", "spec", "dnsConfig")
	containers, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "containers")
	containers = append(containers, map[string]any{"name": "sandbox-dns", "image": image, "args": []any{"-conf", "/etc/coredns/Corefile"},
		"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}, "add": []any{"NET_BIND_SERVICE"}}},
		"resources":       map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "100m", "memory": "32Mi"}},
		"volumeMounts":    []any{map[string]any{"name": "sandbox-dns", "mountPath": "/etc/coredns", "readOnly": true}},
	})
	volumes, _, _ := unstructured.NestedSlice(template.Object, "spec", "podTemplate", "spec", "volumes")
	volumes = append(volumes, map[string]any{"name": "sandbox-dns", "configMap": map[string]any{"name": config.Name}})
	_ = unstructured.SetNestedSlice(template.Object, containers, "spec", "podTemplate", "spec", "containers")
	return unstructured.SetNestedSlice(template.Object, volumes, "spec", "podTemplate", "spec", "volumes")
}
