package gpupod

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/usage"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ownerLabel = "ai.aenix.io/gpupod-uid"
const labelGPUClass = "ai.aenix.io/gpu-class"
const labelCapacityClass = "ai.aenix.io/capacity-class"
const specHash = "ai.aenix.io/pod-spec-hash"

// Config controls exposure in the workload cluster. TLSSecret must exist there.
type Config struct {
	ProxyDomain   string
	HostTemplate  string
	IngressClass  string
	TLSSecret     string
	ClusterIssuer string
	SSHImage      string
}

func Name(p *api.GPUPod) string { return "gpupod-" + string(p.UID) }
func selector(p *api.GPUPod) map[string]string {
	return core.Selector(p.Namespace, map[string]string{ownerLabel: string(p.UID)})
}
func labels(p *api.GPUPod) map[string]string {
	l := core.Labels(p.Namespace, usage.ProductGPUPod, map[string]string{ownerLabel: string(p.UID), api.LabelGPUPod: p.Name})
	capacity := p.Spec.CapacityClass
	if capacity == "" {
		capacity = api.CapacityOnDemand
	}
	l[labelCapacityClass] = string(capacity)
	if p.Spec.GPU != nil {
		l[labelGPUClass] = p.Spec.GPU.Class
	}
	if p.Status.Template != nil {
		l[api.LabelTemplateID] = p.Status.Template.ID
		l[api.LabelTemplateVersion] = strings.ReplaceAll(p.Status.Template.Version, "+", "_")
		if len(l[api.LabelTemplateVersion]) > 63 {
			l[api.LabelTemplateVersion] = l[api.LabelTemplateVersion][:63]
		}
	}
	return l
}

// Render builds only workload-cluster resources; it never copies management Secrets.
func Render(p *api.GPUPod, s api.GPUPodSpec, compute core.Compute, claim, namespace string, cfg Config) (*corev1.Pod, []client.Object, error) {
	name := Name(p)
	meta := func(n string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: n, Namespace: namespace, Labels: labels(p)}
	}
	disk := s.ContainerDisk
	if disk.IsZero() {
		disk = resource.MustParse("20Gi")
	}
	resources := *compute.Resources.DeepCopy()
	resources.Requests[corev1.ResourceEphemeralStorage] = disk
	if resources.Limits == nil {
		resources.Limits = corev1.ResourceList{}
	}
	resources.Limits[corev1.ResourceEphemeralStorage] = disk
	c := corev1.Container{Name: "workload", Image: s.Image, Command: s.Command, Args: s.Args, Resources: resources}
	for _, e := range s.Env {
		v := corev1.EnvVar{Name: e.Name}
		if e.Value != nil {
			v.Value = *e.Value
		} else if e.SecretKeyRef != nil {
			v.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: e.SecretKeyRef.Name}, Key: e.SecretKeyRef.Key}}
		}
		c.Env = append(c.Env, v)
	}
	pod := &corev1.Pod{ObjectMeta: meta(name), Spec: corev1.PodSpec{AutomountServiceAccountToken: core.Ptr(false), EnableServiceLinks: core.Ptr(false), RestartPolicy: corev1.RestartPolicyAlways, TerminationGracePeriodSeconds: core.Ptr(int64(30)), Tolerations: compute.Tolerations}}
	pod.Labels[api.LabelBillable] = "true"
	if s.CapacityClass == api.CapacityInterruptible {
		pod.Labels[core.LabelKueueQueue] = core.LocalQueueName
		pod.Labels["kueue.x-k8s.io/managed"] = "true"
		pod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "kueue.x-k8s.io/admission"}}
	}
	if s.ImagePullSecretName != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: s.ImagePullSecretName}}
	}
	if claim != "" {
		path := s.NetworkVolume.MountPath
		if path == "" {
			path = "/workspace"
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: path})
	}
	pod.Spec.Containers = []corev1.Container{c}
	var objects []client.Object
	ports := append([]api.PodPort(nil), s.Ports...)
	if len(s.SSHPublicKeys) > 0 {
		if !digestImage.MatchString(cfg.SSHImage) {
			return nil, nil, fmt.Errorf("SSH sidecar image must be configured and pinned by sha256")
		}
		for _, pt := range ports {
			if pt.Port == 2222 {
				return nil, nil, fmt.Errorf("port 2222 is reserved for the SSH sidecar")
			}
		}
		// The public keys are data, never shell input. sshd reads the mounted file.
		for _, key := range s.SSHPublicKeys {
			if strings.ContainsAny(key, "\r\n") || !(strings.HasPrefix(key, "ssh-") || strings.HasPrefix(key, "ecdsa-") || strings.HasPrefix(key, "sk-")) {
				return nil, nil, fmt.Errorf("invalid SSH public key")
			}
		}
		objects = append(objects, &corev1.ConfigMap{ObjectMeta: meta(name + "-ssh"), Data: map[string]string{"authorized_keys": strings.Join(s.SSHPublicKeys, "\n") + "\n"}})
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "ssh-keys", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name + "-ssh"}, DefaultMode: core.Ptr(int32(0444))}}})
		sidecar := corev1.Container{Name: "ssh", Image: cfg.SSHImage, Env: []corev1.EnvVar{{Name: "USER_NAME", Value: "cozy"}, {Name: "PUBLIC_KEY_FILE", Value: "/keys/authorized_keys"}, {Name: "PASSWORD_ACCESS", Value: "false"}, {Name: "SUDO_ACCESS", Value: "false"}, {Name: "LOG_STDOUT", Value: "true"}}, Ports: []corev1.ContainerPort{{Name: "ssh", ContainerPort: 2222}}, VolumeMounts: []corev1.VolumeMount{{Name: "ssh-keys", MountPath: "/keys", ReadOnly: true}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")}}}
		sidecar.VolumeMounts = append(sidecar.VolumeMounts, c.VolumeMounts...)
		pod.Spec.Containers = append(pod.Spec.Containers, sidecar)
		ports = append(ports, api.PodPort{Port: 2222, Protocol: "tcp"})
	}
	seen := map[int32]bool{}
	var allowed []netv1.NetworkPolicyPort
	for _, pt := range ports {
		if pt.Port < 1 || pt.Port > 65535 || seen[pt.Port] {
			return nil, nil, fmt.Errorf("invalid or duplicate port %d", pt.Port)
		}
		seen[pt.Port] = true
		svcName := fmt.Sprintf("%s-%d", name, pt.Port)
		svc := &corev1.Service{ObjectMeta: meta(svcName), Spec: corev1.ServiceSpec{Selector: selector(p), Ports: []corev1.ServicePort{{Name: "port", Port: pt.Port, TargetPort: intstr.FromInt32(pt.Port), Protocol: corev1.ProtocolTCP}}}}
		allowed = append(allowed, netv1.NetworkPolicyPort{Protocol: core.Ptr(corev1.ProtocolTCP), Port: core.Ptr(intstr.FromInt32(pt.Port))})
		switch pt.Protocol {
		case "tcp":
			svc.Spec.Type = corev1.ServiceTypeLoadBalancer
		case "", "http":
			if cfg.ProxyDomain == "" {
				return nil, nil, fmt.Errorf("proxy domain is required for HTTP ports")
			}
			tmpl := cfg.HostTemplate
			if tmpl == "" {
				tmpl = "{{.Name}}.{{.Domain}}"
			}
			host, err := core.RenderHost(tmpl, core.HostData{Name: fmt.Sprintf("%s-%d", name, pt.Port), Tenant: core.TenantShort(p.Namespace), Domain: cfg.ProxyDomain})
			if err != nil {
				return nil, nil, err
			}
			if errs := validation.IsDNS1123Subdomain(host); len(errs) > 0 {
				return nil, nil, fmt.Errorf("invalid proxy host: %s", strings.Join(errs, ", "))
			}
			tls := cfg.TLSSecret
			if tls == "" && cfg.ClusterIssuer == "" {
				return nil, nil, fmt.Errorf("TLS secret or cluster issuer is required for HTTP ports")
			}
			if tls == "" {
				tls = svcName + "-tls"
			}
			ing := &netv1.Ingress{ObjectMeta: meta(svcName), Spec: netv1.IngressSpec{TLS: []netv1.IngressTLS{{Hosts: []string{host}, SecretName: tls}}, Rules: []netv1.IngressRule{{Host: host, IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{Paths: []netv1.HTTPIngressPath{{Path: "/", PathType: core.Ptr(netv1.PathTypePrefix), Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: svcName, Port: netv1.ServiceBackendPort{Number: pt.Port}}}}}}}}}}}
			if cfg.IngressClass != "" {
				ing.Spec.IngressClassName = core.Ptr(cfg.IngressClass)
			}
			if cfg.ClusterIssuer != "" {
				ing.Annotations = map[string]string{"cert-manager.io/cluster-issuer": cfg.ClusterIssuer}
			}
			objects = append(objects, ing)
		default:
			return nil, nil, fmt.Errorf("unsupported port protocol %q", pt.Protocol)
		}
		objects = append(objects, svc)
	}
	// Egress is denied until the provider applies an explicit additive policy.
	policy := &netv1.NetworkPolicy{ObjectMeta: meta(name), Spec: netv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: selector(p)}, PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}}}
	if len(allowed) > 0 {
		policy.Spec.Ingress = []netv1.NetworkPolicyIngressRule{{Ports: allowed}}
	}
	objects = append(objects, policy)
	b, _ := json.Marshal(struct {
		Spec   corev1.PodSpec
		Keys   []string
		Labels map[string]string
	}{pod.Spec, s.SSHPublicKeys, pod.Labels})
	sum := sha256.Sum256(b)
	pod.Annotations = map[string]string{specHash: hex.EncodeToString(sum[:])}
	return pod, objects, nil
}
