//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// The workshop has no public IPs for nested LoadBalancers. Exact SNI routes
// bridge to the existing KubeVirt mirror; TLS terminates at the customer ingress.
// No wildcard certificate, insecure client TLS or root-controller mutation is used.
func workloadTLS(t *testing.T, tenant, selector string) {
	t.Helper()
	if tenant == "tenant-aiprov" {
		return
	}
	if tenant != "tenant-aicust1" && tenant != "tenant-aicust2" {
		t.Fatal("workload route outside authorized tenants")
	}
	customer := strings.TrimPrefix(tenant, "tenant-")
	raw, err := cp(customer, nil, "-n", tenant, "get", "ingress", "-l", selector, "-o", "json")
	if err != nil {
		t.Fatal("cannot inspect workload ingress")
	}
	var list networkingv1.IngressList
	if json.Unmarshal(raw, &list) != nil || len(list.Items) == 0 {
		t.Fatal("expected workload ingress missing")
	}
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range list.Items {
		for _, rule := range source.Spec.Rules {
			host := rule.Host
			if !workloadHostAllowed(host, tenant) {
				t.Fatal("workload ingress hostname outside customer domain")
			}
			sum := sha256.Sum256([]byte(host))
			name := "cozyai-e2e-route-" + hex.EncodeToString(sum[:10])
			class := "tenant-root"
			pathType := networkingv1.PathTypePrefix
			ingress := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tenant, Labels: map[string]string{"ai.aenix.io/e2e": "workload-route", "ai.aenix.io/source-uid": string(source.UID)}, Annotations: map[string]string{"nginx.ingress.kubernetes.io/ssl-passthrough": "true", "nginx.ingress.kubernetes.io/backend-protocol": "HTTPS", "nginx.ingress.kubernetes.io/ssl-redirect": "false", "nginx.ingress.kubernetes.io/proxy-read-timeout": "630"}}, Spec: networkingv1.IngressSpec{IngressClassName: &class, TLS: []networkingv1.IngressTLS{{Hosts: []string{host}}}, Rules: []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &pathType, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "computeplane-cluster-ingress-nginx", Port: networkingv1.ServiceBackendPort{Number: 443}}}}}}}}}}}
			ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
			created, err := k.NetworkingV1().Ingresses(tenant).Create(ctx, ingress, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				created, err = k.NetworkingV1().Ingresses(tenant).Get(ctx, name, metav1.GetOptions{})
				if err == nil && created.Labels["ai.aenix.io/source-uid"] != string(source.UID) {
					c()
					t.Fatal("existing workload route has another owner")
				}
			}
			c()
			if err != nil {
				t.Fatal("root workload route creation failed")
			}
			uid := types.UID(created.UID)
			t.Cleanup(func() {
				ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
				defer c()
				if err := k.NetworkingV1().Ingresses(tenant).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
					t.Error("root workload route cleanup failed")
				}
			})
			certificate := ""
			for _, tls := range source.Spec.TLS {
				for _, h := range tls.Hosts {
					if h == host {
						certificate = tls.SecretName
					}
				}
			}
			if certificate == "" {
				t.Fatal("workload ingress has no TLS certificate reference")
			}
			poll(t, "customer certificate Ready", 5*time.Minute, func() bool {
				raw, err := cp(customer, nil, "-n", source.Namespace, "get", "certificate", certificate, "-o", "json")
				if err != nil {
					return false
				}
				var obj struct {
					Status struct{ Conditions []metav1.Condition }
				}
				if json.Unmarshal(raw, &obj) != nil {
					return false
				}
				for _, condition := range obj.Status.Conditions {
					if condition.Type == "Ready" && condition.Status == metav1.ConditionTrue {
						return true
					}
				}
				return false
			})
			t.Logf("Customer certificate Ready and exact SNI route installed: %s", host)
		}
	}
}

func workloadHostAllowed(host, tenant string) bool {
	if tenant != "tenant-aicust1" && tenant != "tenant-aicust2" {
		return false
	}
	if strings.ContainsAny(host, "*:/ ") {
		return false
	}
	return strings.HasSuffix(host, "."+tenant+".workshop.aenix.io") || strings.HasSuffix(host, "."+strings.TrimPrefix(tenant, "tenant-")+".workshop.aenix.io")
}

func TestLocalWorkloadHostScope(t *testing.T) {
	for _, tc := range []struct {
		host, tenant string
		want         bool
	}{
		{"engine.tenant-aicust1.workshop.aenix.io", "tenant-aicust1", true},
		{"notebook.aicust2.workshop.aenix.io", "tenant-aicust2", true},
		{"engine.tenant-aicust2.workshop.aenix.io", "tenant-aicust1", false},
		{"*.aicust1.workshop.aenix.io", "tenant-aicust1", false},
		{"engine.aepdev.workshop.aenix.io", "tenant-aicust1", false},
		{"ai.workshop.aenix.io", "tenant-aicust1", false},
	} {
		if got := workloadHostAllowed(tc.host, tc.tenant); got != tc.want {
			t.Errorf("%s: got %t", tc.host, got)
		}
	}
}
