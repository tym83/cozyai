package model

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPendingCodeOwnership(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	digest := "sha256:" + strings.Repeat("a", 64)
	yes := true
	for _, tc := range []struct {
		name    string
		owned   bool
		message string
		want    string
	}{
		{"owned", true, `{"approvalRequired":true,"digest":"` + digest + `"}`, digest},
		{"foreign", false, `{"approvalRequired":true,"digest":"` + digest + `"}`, ""},
		{"invalid", true, `{"approvalRequired":true,"digest":"bad"}`, ""},
		{"forged", true, `{"approvalRequired":true,"digest":"` + digest + `","approvedBy":"admin"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "download", Namespace: "tenant", UID: "job"}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "tenant", Labels: map[string]string{"batch.kubernetes.io/job-name": "download"}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "download", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: tc.message}}}}}}
			if tc.owned {
				pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", UID: job.UID, Controller: &yes}}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
			got, err := pendingCodeDigest(context.Background(), c, job)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestCodeApprovalMustMatchDigestAndTrust(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	digest := "sha256:" + strings.Repeat("b", 64)
	for _, trust := range []bool{false, true} {
		a := &api.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "approve", Namespace: "tenant"}, Spec: api.ModelApprovalSpec{Model: api.ModelReference{Kind: "Model", Name: "model"}, Digest: digest, TrustRemoteCode: trust}}
		r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(a).Build()}
		got, err := r.approvedCodeDigest(context.Background(), "tenant", "model", digest)
		if err != nil || (got != "") != trust {
			t.Fatalf("trust=%v got %q, %v", trust, got, err)
		}
		got, err = r.approvedCodeDigest(context.Background(), "other", "model", digest)
		if err != nil || got != "" {
			t.Fatal("cross-tenant approval")
		}
	}
}
