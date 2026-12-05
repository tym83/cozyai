package workbench

import (
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// This validates API defaulting/admission, not running workers or a live source.
func TestIngestionWorkerEnvtest(t *testing.T) {
	if os.Getenv("COZYAI_WORKBENCH_ENVTEST") != "1" {
		t.Skip("run in CI or the authorized workshop builder")
	}
	environment := &envtest.Environment{DownloadBinaryAssets: true, DownloadBinaryAssetsVersion: "1.35.0"}
	cfg, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	cl, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	k, c := ingestionFixture()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k.Namespace, Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}}}
	if err := cl.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	objects, workload, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range append(objects, workload) {
		if err := cl.Create(t.Context(), object); err != nil {
			t.Fatalf("API rejected %T: %v", object, err)
		}
	}
	// envtest has no StatefulSet controller. Submit its Pod template directly to
	// prove restricted PodSecurity admission accepts the rendered security context.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: workload.Name + "-0", Namespace: k.Namespace, Labels: workload.Spec.Template.Labels}, Spec: *workload.Spec.Template.Spec.DeepCopy()}
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "audit-spool", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "audit-spool-" + pod.Name}}})
	if err := cl.Create(t.Context(), pod); err != nil {
		t.Fatal("restricted worker template rejected", err)
	}
}
