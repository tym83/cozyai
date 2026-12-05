package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

const (
	// OwnerLabel binds parser resources to their derived attempt identity.
	OwnerLabel = "ai.aenix.io/parser-owner"
	// AttemptLabel records the immutable parser attempt identifier.
	AttemptLabel = "ai.aenix.io/parser-attempt"
)

// Config is trusted ingestion orchestration input, never document metadata.
// Every attempt uses its own namespace and PVCs; no sibling documents or
// credentials are mounted into the untrusted parser process.
type Config struct {
	Tenant                string `json:"tenant"`
	KnowledgeUID          string `json:"knowledgeUID"`
	Attempt               string `json:"attempt"`
	Image                 string `json:"image"`
	RuntimeClass          string `json:"runtimeClass"`
	EncryptedStorageClass string `json:"encryptedStorageClass"`
	Format                string `json:"format"`
	InputSHA256           string `json:"inputSHA256"`
}

// Plan contains isolation resources and the immutable parser Job.
type Plan struct {
	Namespace *corev1.Namespace
	Prepare   []client.Object
	Job       *batchv1.Job
}

// Build validates trusted settings and constructs an isolated parser attempt.
func Build(c Config) (Plan, error) {
	if len(validation.IsDNS1123Label(c.Tenant)) != 0 || c.KnowledgeUID == "" || len(c.KnowledgeUID) > 128 || !attemptPattern.MatchString(c.Attempt) || !digestPattern.MatchString(c.InputSHA256) {
		return Plan{}, errors.New("invalid parser identity")
	}
	parts := strings.Split(c.Image, "@sha256:")
	if len(parts) != 2 || parts[0] == "" || !digestPattern.MatchString(parts[1]) || strings.ContainsAny(c.Image, " \n\r\t") {
		return Plan{}, errors.New("digest-pinned parser image required")
	}
	if len(validation.IsDNS1123Subdomain(c.RuntimeClass)) != 0 || len(validation.IsDNS1123Subdomain(c.EncryptedStorageClass)) != 0 {
		return Plan{}, errors.New("sandbox runtime and encrypted storage class required")
	}
	switch c.Format {
	case "pdf", "docx", "html", "md":
	default:
		return Plan{}, errors.New("unsupported parser format")
	}
	sum := sha256.Sum256([]byte(c.Tenant + "\x00" + c.KnowledgeUID + "\x00" + c.Attempt))
	identity := hex.EncodeToString(sum[:16])
	namespace := "wbparse-" + identity
	labels := func() map[string]string {
		return map[string]string{api.LabelManaged: labelTrue, api.LabelTenant: c.Tenant, OwnerLabel: identity, AttemptLabel: c.Attempt}
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels()}
	}
	nsLabels := labels()
	nsLabels["pod-security.kubernetes.io/enforce"] = restrictedPolicy
	nsLabels["pod-security.kubernetes.io/enforce-version"] = "latest"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, Labels: nsLabels}}
	policy := &netv1.NetworkPolicy{ObjectMeta: meta("isolation"), Spec: netv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}}}
	sa := &corev1.ServiceAccount{ObjectMeta: meta(parserName), AutomountServiceAccountToken: new(false)}
	claim := func(name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: meta(name), Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: new(c.EncryptedStorageClass), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}}
	}
	job := &batchv1.Job{ObjectMeta: meta("parse"), Spec: batchv1.JobSpec{BackoffLimit: new(int32(0)), ActiveDeadlineSeconds: new(int64(180)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels()}, Spec: corev1.PodSpec{
		ServiceAccountName: parserName, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false), RuntimeClassName: new(c.RuntimeClass), RestartPolicy: corev1.RestartPolicyNever, TerminationGracePeriodSeconds: new(int64(5)),
		DNSPolicy: corev1.DNSNone, DNSConfig: &corev1.PodDNSConfig{Nameservers: []string{"127.0.0.1"}},
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), RunAsUser: new(int64(65532)), RunAsGroup: new(int64(65532)), FSGroup: new(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Volumes: []corev1.Volume{
			{Name: inputVolumeName, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: inputVolumeName, ReadOnly: true}}},
			{Name: outputVolumeName, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: outputVolumeName}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: new(resource.MustParse("128Mi"))}}},
		},
		Containers: []corev1.Container{{
			Name: parserName, Image: c.Image, Args: []string{"--attempt=" + c.Attempt, "--sha256=" + c.InputSHA256, "--format=" + c.Format},
			SecurityContext:          &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			VolumeMounts:             []corev1.VolumeMount{{Name: inputVolumeName, MountPath: "/input", ReadOnly: true}, {Name: outputVolumeName, MountPath: "/output"}, {Name: "tmp", MountPath: "/tmp"}},
			Resources:                corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("256Mi")}},
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		}},
	}}}}
	return Plan{Namespace: ns, Prepare: []client.Object{policy, sa, claim(inputVolumeName), claim(outputVolumeName)}, Job: job}, nil
}
