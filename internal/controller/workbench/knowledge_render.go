package workbench

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workbench/service"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const knowledgeOwner = "ai.aenix.io/knowledge-uid"

func knowledgeName(k *api.AIKnowledgeBase) string {
	sum := sha256.Sum256([]byte(k.UID))
	return "kb-" + hex.EncodeToString(sum[:12])
}
func knowledgeLabels(k *api.AIKnowledgeBase) map[string]string {
	return core.Labels(k.Namespace, "", map[string]string{knowledgeOwner: string(k.UID)})
}
func metadata(k *api.AIKnowledgeBase, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: k.Namespace, Labels: knowledgeLabels(k)}
}
func secretVolume(name, secret string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret}}}
}

func renderKnowledge(k *api.AIKnowledgeBase, c KnowledgeRuntime) ([]client.Object, *batchv1.Job) {
	name := knowledgeName(k)
	threshold := k.Spec.GroundingThresholdPercent
	if threshold == 0 {
		threshold = 90
	}
	config, _ := json.Marshal(service.Knowledge{AISystem: k.Spec.AISystem, Name: k.Name, Dimensions: int(k.Spec.Dimensions), EmbeddingModel: k.Spec.EmbeddingModel, AnswerModel: k.Spec.AnswerModel, GroundingModel: k.Spec.GroundingModel, GroundingThresholdPercent: int(threshold), Suspended: k.Spec.Suspended})
	source, _ := json.Marshal(k.Spec.Sources)
	cm := &corev1.ConfigMap{ObjectMeta: metadata(k, name), Data: map[string]string{"knowledge.json": string(config), "sources.json": string(source)}}
	runtimeJSON, _ := json.Marshal(c)
	revision := sha256.Sum256(append(runtimeJSON, config...))
	revisionID := hex.EncodeToString(revision[:8])
	labels := knowledgeLabels(k)
	labels["ai.aenix.io/qdrant-access"] = "true"
	security := &corev1.SecurityContext{AllowPrivilegeEscalation: core.Ptr(false), ReadOnlyRootFilesystem: core.Ptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	podSecurity := &corev1.PodSecurityContext{RunAsNonRoot: core.Ptr(true), RunAsUser: core.Ptr(int64(65532)), RunAsGroup: core.Ptr(int64(65532)), FSGroup: core.Ptr(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	mounts := []corev1.VolumeMount{{Name: "audit-spool", MountPath: "/var/lib/workbench"}, {Name: "audit-token", MountPath: "/etc/workbench/audit", ReadOnly: true}, {Name: "config", MountPath: "/etc/workbench", ReadOnly: true}, {Name: "serving-tls", MountPath: "/etc/workbench/tls", ReadOnly: true}, {Name: "client-tls", MountPath: "/etc/workbench/mtls", ReadOnly: true}, {Name: "trust", MountPath: "/etc/workbench/trust", ReadOnly: true}}
	volumes := []corev1.Volume{secretVolume("audit-token", c.AuditTokenSecret), {Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}, secretVolume("serving-tls", c.ServingTLSSecret), secretVolume("client-tls", c.ClientTLSSecret), secretVolume("trust", c.TrustBundleSecret)}
	env := []corev1.EnvVar{{Name: "SSL_CERT_FILE", Value: "/etc/workbench/trust/ca.crt"}}
	args := []string{"--audit-url=" + c.AuditURL, "--tenant=" + k.Namespace, "--group=" + c.Group, "--oidc-issuer=" + c.IssuerURL, "--oidc-audience=" + c.Audience, "--gateway=" + c.GatewayURL, "--qdrant=" + c.QdrantURL, "--collection=" + name}
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/workbench-api", "--probe-ready", "--probe-server-name=" + name + "." + k.Namespace + ".svc"}}}, TimeoutSeconds: 10, PeriodSeconds: 15, FailureThreshold: 3}
	deployment := &appsv1.StatefulSet{ObjectMeta: metadata(k, name), Spec: appsv1.StatefulSetSpec{ServiceName: name, PodManagementPolicy: appsv1.ParallelPodManagement, PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType, WhenScaled: appsv1.RetainPersistentVolumeClaimRetentionPolicyType}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "audit-spool", Labels: knowledgeLabels(k)}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: core.Ptr(c.AuditStorageClass), Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}}, Replicas: core.Ptr(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{knowledgeOwner: string(k.UID), "app.kubernetes.io/component": "retrieval"}}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{"ai.aenix.io/config-revision": revisionID}}, Spec: corev1.PodSpec{AutomountServiceAccountToken: core.Ptr(false), SecurityContext: podSecurity, TerminationGracePeriodSeconds: core.Ptr(int64(40)), Volumes: volumes, Containers: []corev1.Container{{Name: "retrieval", Image: c.Image, Args: args, SecurityContext: security, VolumeMounts: mounts, Env: append(append([]corev1.EnvVar{}, env...), corev1.EnvVar{Name: "QDRANT_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: c.ReadKeySecret}, Key: "read-only-api-key"}}}), Ports: []corev1.ContainerPort{{Name: "https", ContainerPort: 8443}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}}, ReadinessProbe: probe}}}}}}
	deployment.Spec.Template.Labels["app.kubernetes.io/component"] = "retrieval"
	deployment.Spec.Template.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: deployment.Spec.Selector.DeepCopy()}}
	svc := &corev1.Service{ObjectMeta: metadata(k, name), Spec: corev1.ServiceSpec{Selector: deployment.Spec.Selector.MatchLabels, Ports: []corev1.ServicePort{{Name: "https", Port: 8443, TargetPort: intstr.FromInt32(8443)}}}}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metadata(k, name), Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: core.Ptr(intstr.FromInt32(1)), Selector: deployment.Spec.Selector.DeepCopy()}}
	jobLabels := knowledgeLabels(k)
	jobLabels["ai.aenix.io/qdrant-access"] = "true"
	job := &batchv1.Job{ObjectMeta: metadata(k, name+"-index-"+revisionID), Spec: batchv1.JobSpec{BackoffLimit: core.Ptr(int32(3)), ActiveDeadlineSeconds: core.Ptr(int64(600)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: jobLabels}, Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: core.Ptr(false), SecurityContext: podSecurity.DeepCopy(), Volumes: []corev1.Volume{secretVolume("client-tls", c.ClientTLSSecret), secretVolume("trust", c.TrustBundleSecret), secretVolume("writer", c.WriteKeySecret)}, Containers: []corev1.Container{{Name: "initialize", Image: c.Image, Command: []string{"/workbench-index"}, Args: []string{"--qdrant=" + c.QdrantURL, "--collection=" + name, "--dimensions=" + strconv.Itoa(int(k.Spec.Dimensions))}, Env: env, SecurityContext: security.DeepCopy(), VolumeMounts: []corev1.VolumeMount{{Name: "client-tls", MountPath: "/etc/workbench/mtls", ReadOnly: true}, {Name: "trust", MountPath: "/etc/workbench/trust", ReadOnly: true}, {Name: "writer", MountPath: "/etc/workbench/qdrant", ReadOnly: true}}, Resources: *deployment.Spec.Template.Spec.Containers[0].Resources.DeepCopy()}}}}}}
	network := &netv1.NetworkPolicy{ObjectMeta: metadata(k, name), Spec: netv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{knowledgeOwner: string(k.UID)}}, PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}, Ingress: []netv1.NetworkPolicyIngressRule{{From: []netv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"ai.aenix.io/workbench-client": "true"}}}}, Ports: []netv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(8443)), Protocol: core.Ptr(corev1.ProtocolTCP)}}}}}}
	for _, rule := range c.Egress {
		network.Spec.Egress = append(network.Spec.Egress, netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{{IPBlock: &netv1.IPBlock{CIDR: rule.CIDR}}}, Ports: []netv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(rule.Port)), Protocol: core.Ptr(corev1.ProtocolTCP)}}})
	}
	network.Spec.Egress = append(network.Spec.Egress, netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}}}}, Ports: []netv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(53)), Protocol: core.Ptr(corev1.ProtocolUDP)}, {Port: core.Ptr(intstr.FromInt32(53)), Protocol: core.Ptr(corev1.ProtocolTCP)}}})
	return []client.Object{cm, network, pdb, svc, deployment}, job
}
