package inference

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/inferenceproxy"
)

func (r *Reconciler) backendToken(ctx context.Context, e *api.InferenceEndpoint, remote client.Client, namespace string) (string, error) {
	name := inferenceproxy.SecretName(string(e.UID))
	key := client.ObjectKey{Namespace: r.Options.ControllerNamespace, Name: name}
	var secret corev1.Secret
	if err := r.Get(ctx, key, &secret); apierrors.IsNotFound(err) {
		bytes := make([]byte, 32)
		if _, err := rand.Read(bytes); err != nil {
			return "", err
		}
		secret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: key.Namespace, Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: e.Namespace, api.LabelEndpoint: e.Name}}, Data: map[string][]byte{"token": []byte(hex.EncodeToString(bytes))}}
		if err := r.Create(ctx, &secret); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if len(secret.Data["token"]) < 32 {
		return "", fmt.Errorf("backend token is invalid")
	}
	projected := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: secret.Labels}, Data: map[string][]byte{"token": secret.Data["token"]}}
	if err := core.Apply(ctx, remote, projected); err != nil {
		return "", err
	}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: key.Namespace, Labels: secret.Labels}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
	binding := &rbacv1.RoleBinding{ObjectMeta: role.ObjectMeta, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cozyai-gateway", Namespace: key.Namespace}}}
	for _, obj := range []client.Object{role, binding} {
		if err := core.Apply(ctx, r.Client, obj); err != nil {
			return "", err
		}
	}
	return name, nil
}

func ConfigureRemote(e *api.InferenceEndpoint, d *appsv1.Deployment, svc *corev1.Service, secret string, opts core.Options) (*networkingv1.Ingress, string, error) {
	if !digestImage.MatchString(opts.Images.BackendProxy) {
		return nil, "", fmt.Errorf("backend proxy image must be digest-pinned")
	}
	host := d.Name + "." + e.Namespace + "." + opts.Domain
	if opts.Domain == "" || len(validation.IsDNS1123Subdomain(host)) > 0 || opts.WorkloadIngressClass == "" || opts.WorkloadIngressIssuer == "" || opts.WorkloadIngressNamespace == "" {
		return nil, "", fmt.Errorf("workload HTTPS ingress configuration is required")
	}
	d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, corev1.Volume{Name: "backend-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, DefaultMode: core.Ptr[int32](0o440)}}})
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "gateway-proxy", Image: opts.Images.BackendProxy, Args: []string{"--backend-proxy", fmt.Sprintf("--metrics-upstream-port=%d", metricsUpstreamPort(e))}, Ports: []corev1.ContainerPort{{Name: "proxy", ContainerPort: 8084}, {Name: metricsPortName, ContainerPort: 8085}}, VolumeMounts: []corev1.VolumeMount{{Name: "backend-token", MountPath: "/etc/cozyai/backend", ReadOnly: true}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("32Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}}, SecurityContext: &corev1.SecurityContext{RunAsNonRoot: new(true), RunAsUser: core.Ptr[int64](65532), AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapabilities}}}, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8084)}}}})
	core.ConfigureTelemetry(&d.Spec.Template.Spec.Containers[len(d.Spec.Template.Spec.Containers)-1], opts.WorkloadTelemetrySecret)
	svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: "proxy", Port: 8084, TargetPort: intstr.FromInt32(8084)})
	pathType := networkingv1.PathTypePrefix
	ingress := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace, Labels: d.Labels, Annotations: map[string]string{"cert-manager.io/cluster-issuer": opts.WorkloadIngressIssuer, "nginx.ingress.kubernetes.io/proxy-buffering": "off", "nginx.ingress.kubernetes.io/proxy-read-timeout": "630", "nginx.ingress.kubernetes.io/proxy-body-size": "64m"}}, Spec: networkingv1.IngressSpec{IngressClassName: &opts.WorkloadIngressClass, TLS: []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: d.Name + "-tls"}}, Rules: []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &pathType, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: svc.Name, Port: networkingv1.ServiceBackendPort{Number: 8084}}}}}}}}}}}
	return ingress, "https://" + host, nil
}

func AllowRemoteIngress(policy *networkingv1.NetworkPolicy, opts core.Options) {
	policy.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": opts.WorkloadIngressNamespace}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "ingress-nginx", "app.kubernetes.io/component": "controller"}}}}, Ports: []networkingv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(8084))}}}}
}

func metricsUpstreamPort(e *api.InferenceEndpoint) int {
	if e.Spec.Backend == api.BackendTriton {
		return 8002
	}
	return 8000
}

func metricsContainer(e *api.InferenceEndpoint, image string) corev1.Container {
	return corev1.Container{Name: "metrics-proxy", Image: image, Args: []string{"--metrics-proxy", fmt.Sprintf("--metrics-upstream-port=%d", metricsUpstreamPort(e))}, Ports: []corev1.ContainerPort{{Name: metricsPortName, ContainerPort: 8085}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("32Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}}, SecurityContext: &corev1.SecurityContext{RunAsNonRoot: new(true), RunAsUser: core.Ptr[int64](65532), AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapabilities}}}, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8085)}}}}
}
