package workbench

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/parser"
)

const ingestionComponent = "ingestion"

// renderIngestionWorker uses only approved Secret references. The worker has no
// Secret read privileges or workload mutation rights; per-attempt exec grants
// are owned by the controller and gated by request admission.
func renderIngestionWorker(k *api.AIKnowledgeBase, c KnowledgeRuntime) ([]client.Object, *appsv1.StatefulSet, error) {
	cm, _, err := renderIngestionMigration(k, c)
	if err != nil {
		return nil, nil, err
	}
	var approval IngestionRuntime
	for _, candidate := range c.Ingestion {
		if candidate.KnowledgeName == k.Name && candidate.KnowledgeUID == string(k.UID) {
			approval = candidate
		}
	}
	name := knowledgeName(k) + "-ingest"
	labels := knowledgeLabels(k)
	labels[componentLabel] = ingestionComponent
	labels["ai.aenix.io/qdrant-access"] = labelTrue
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{knowledgeOwner: string(k.UID), componentLabel: ingestionComponent}}
	sa := &corev1.ServiceAccount{ObjectMeta: metadata(k, name), AutomountServiceAccountToken: new(false)}
	role := &rbacv1.Role{ObjectMeta: metadata(k, name), Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, ResourceNames: parser.AccessRequestNames(string(k.UID)), Verbs: []string{"get", "delete"}},
	}}
	binding := &rbacv1.RoleBinding{ObjectMeta: metadata(k, name), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: k.Namespace}}}
	projection := func(secret, key, path string) corev1.VolumeProjection {
		return corev1.VolumeProjection{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Items: []corev1.KeyToPath{{Key: key, Path: path}}}}
	}
	sources := []corev1.VolumeProjection{
		projection(approval.DatabaseSecret, "database-dsn", "database-dsn"), projection(approval.GatewayTokenSecret, "token", "gateway-token"),
		projection(c.WriteKeySecret, "api-key", "qdrant-key"), projection(c.AuditTokenSecret, "token", "audit-token"),
		projection(c.TrustBundleSecret, "ca.crt", "ca.crt"), projection(c.ClientTLSSecret, "tls.crt", "tls.crt"), projection(c.ClientTLSSecret, "tls.key", "tls.key"),
	}
	for _, source := range approval.Sources {
		sources = append(sources, projection(source.CredentialsSecretName, "credentials.json", "source-"+source.Source.Name+".json"))
	}
	probe := func(mode string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{ingestionBinary, mode}}}, TimeoutSeconds: 3, PeriodSeconds: 5, FailureThreshold: 3}
	}
	workload := &appsv1.StatefulSet{ObjectMeta: metadata(k, name), Spec: appsv1.StatefulSetSpec{
		ServiceName: name, Replicas: new(int32(2)), PodManagementPolicy: appsv1.ParallelPodManagement, Selector: selector,
		PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType, WhenScaled: appsv1.RetainPersistentVolumeClaimRetentionPolicyType},
		VolumeClaimTemplates:                 []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: auditVolume, Labels: knowledgeLabels(k)}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: new(c.AuditStorageClass), Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
			ServiceAccountName: name, AutomountServiceAccountToken: new(true), TerminationGracePeriodSeconds: new(int64(90)),
			SecurityContext:           &corev1.PodSecurityContext{RunAsNonRoot: new(true), RunAsUser: new(int64(65532)), RunAsGroup: new(int64(65532)), FSGroup: new(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: selector.DeepCopy()}},
			Volumes: []corev1.Volume{
				{Name: configName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: cm.Name}}}},
				{Name: credentialsVolume, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{DefaultMode: new(int32(0o440)), Sources: sources}}},
			},
			Containers: []corev1.Container{{
				Name: ingestionComponent, Image: c.Image, Command: []string{ingestionBinary},
				Env:             []corev1.EnvVar{{Name: "SSL_CERT_FILE", Value: "/etc/workbench/ingestion-credentials/ca.crt"}},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{allCapabilities}}},
				VolumeMounts:    []corev1.VolumeMount{{Name: configName, MountPath: workbenchConfigPath, ReadOnly: true}, {Name: credentialsVolume, MountPath: "/etc/workbench/ingestion-credentials", ReadOnly: true}, {Name: auditVolume, MountPath: "/var/lib/workbench"}},
				Resources:       corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}},
				StartupProbe:    probe("--probe-live"), LivenessProbe: probe("--probe-live"), ReadinessProbe: probe("--probe-ready"),
			}},
		}},
	}}
	workload.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold = 60
	bytes, _ := json.Marshal(workload.Spec)
	digest := sha256.Sum256(bytes)
	workload.Spec.Template.Annotations = map[string]string{"ai.aenix.io/config-revision": hex.EncodeToString(digest[:])}
	service := &corev1.Service{ObjectMeta: metadata(k, name), Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Selector: selector.MatchLabels}}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metadata(k, name), Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: new(intstr.FromInt32(1)), Selector: selector.DeepCopy()}}
	return []client.Object{sa, role, binding, service, pdb}, workload, nil
}
