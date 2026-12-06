package parser

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSessionRejectsIsolationAndIdentityDrift(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Pod)
	}{
		{"image", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "untrusted:latest" }},
		{"runtime", func(p *corev1.Pod) { p.Spec.RuntimeClassName = new("native") }},
		{"secret", func(p *corev1.Pod) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "secret"}}}}
		}},
		{"namespace UID", func(p *corev1.Pod) { p.OwnerReferences[0].UID = "recreated" }},
		{"host mount", func(p *corev1.Pod) {
			p.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}
		}},
		{"deadline", func(p *corev1.Pod) { p.Spec.ActiveDeadlineSeconds = nil }},
		{"finished", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }},
		{"ephemeral container", func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "extra", Image: "other"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := reservationConfig()
			pod, err := SessionPod(cfg, "namespace-uid")
			if err != nil {
				t.Fatal(err)
			}
			pod.UID = "pod-uid"
			plan, err := Build(cfg)
			if err != nil {
				t.Fatal(err)
			}
			plan.Namespace.UID = "namespace-uid"
			cl := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(pod, plan.Namespace).Build()
			if _, err := CheckSession(t.Context(), cl, cfg, "namespace-uid"); err != nil {
				t.Fatal(err)
			}
			changed := pod.DeepCopy()
			tc.mutate(changed)
			// Seed a second fake client so status-subresource defaulting cannot hide drift.
			cl = fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(changed, plan.Namespace).Build()
			if _, err := CheckSession(t.Context(), cl, cfg, "namespace-uid"); err == nil {
				t.Fatal("unsafe session accepted")
			}
		})
	}
}

func TestSessionContainsNoDocumentIdentity(t *testing.T) {
	c := reservationConfig()
	p, err := SessionPod(c, "namespace-uid")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != SessionName || *p.Spec.ActiveDeadlineSeconds != 300 || len(p.Spec.Containers[0].Args) != 0 || len(p.Spec.Containers[0].Env) != 0 || len(p.Spec.Containers[0].EnvFrom) != 0 || *p.Spec.AutomountServiceAccountToken {
		t.Fatal("unsafe session plan")
	}
	if len(p.OwnerReferences) != 1 || p.OwnerReferences[0].UID != "namespace-uid" {
		t.Fatal("missing namespace owner")
	}
}
