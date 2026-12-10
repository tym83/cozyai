//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

type crFixture struct {
	api          dynamic.ResourceInterface
	name, tenant string
	t            *testing.T
}

func createCR(t *testing.T, tenant, resource, kind string, spec map[string]any) *crFixture {
	t.Helper()
	f := &crFixture{resourceClient(t, managementConfig(t), tenant, resource), fmt.Sprintf("e2e-%d", time.Now().UnixNano()), tenant, t}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": kind, "metadata": map[string]any{"name": f.name, "namespace": tenant, "labels": map[string]any{"ai.aenix.io/e2e": "acceptance"}}, "spec": spec}}
	if _, err := f.api.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.remove() })
	return f
}

func (f *crFixture) remove() {
	f.t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 2*time.Minute)
	defer c()
	if err := f.api.Delete(ctx, f.name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		f.t.Error("CR cleanup failed", err)
		return
	}
	for {
		_, err := f.api.Get(ctx, f.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return
		}
		if err != nil {
			f.t.Error("CR deletion not confirmed", err)
			return
		}
		select {
		case <-ctx.Done():
			f.t.Error("CR finalizer cleanup timed out")
			return
		case <-time.After(time.Second):
		}
	}
}

func (f *crFixture) get() *unstructured.Unstructured {
	f.t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	obj, err := f.api.Get(ctx, f.name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatal(err)
	}
	return obj
}

func (f *crFixture) phase(phase string) *unstructured.Unstructured {
	f.t.Helper()
	var obj *unstructured.Unstructured
	poll(f.t, "GPUPod/volume phase "+phase, 5*time.Minute, func() bool {
		obj = f.get()
		p, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		return p == phase
	})
	return obj
}

func (f *crFixture) patch(spec map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(map[string]any{"spec": spec})
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	if _, err := f.api.Patch(ctx, f.name, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *crFixture) exec(args ...string) []byte {
	f.t.Helper()
	obj := f.get()
	ns, _, _ := unstructured.NestedString(obj.Object, "status", "workload", "namespace")
	pod, _, _ := unstructured.NestedString(obj.Object, "status", "podName")
	if ns == "" || pod == "" {
		f.t.Fatal("GPUPod workload reference missing")
	}
	out, err := cp(strings.TrimPrefix(f.tenant, "tenant-"), nil, append([]string{"-n", ns, "exec", pod, "-c", "workload", "--"}, args...)...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func gpuFixture(t *testing.T, tenant, volume string, requested ...int64) *crFixture {
	count := int64(1)
	if len(requested) > 0 {
		count = requested[0]
	}
	spec := map[string]any{"image": "busybox:1.37", "gpu": map[string]any{"class": "h100-sim", "count": count}, "command": []any{"sh", "-ec", "exec sleep 7200"}, "containerDisk": "1Gi"}
	if volume != "" {
		spec["networkVolume"] = map[string]any{"name": volume, "mountPath": "/workspace"}
	}
	return createCR(t, tenant, "gpupods", "GPUPod", spec)
}

func placement(t *testing.T, r *result) {
	rawLock, err := os.ReadFile("fixtures/workers.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]string{}
	if json.Unmarshal(rawLock, &images) != nil || images["sandbox"] == "" {
		t.Fatal("fixture image missing")
	}
	template := createCR(t, "", "gpupodtemplates", "GPUPodTemplate", map[string]any{"id": "e2e-placement", "version": fmt.Sprint(time.Now().UnixNano()), "displayName": "Acceptance GPU placement", "image": images["sandbox"]})
	templateSpec, _, _ := unstructured.NestedMap(template.get().Object, "spec")
	f := createCR(t, "tenant-aicust1", "gpupods", "GPUPod", map[string]any{"template": map[string]any{"id": templateSpec["id"], "version": templateSpec["version"]}, "gpu": map[string]any{"class": "h100-sim", "count": int64(1)}, "containerDisk": "1Gi"})
	obj := f.phase("Running")
	ns, _, _ := unstructured.NestedString(obj.Object, "status", "workload", "namespace")
	name, _, _ := unstructured.NestedString(obj.Object, "status", "podName")
	raw, err := cp("aicust1", nil, "-n", ns, "get", "pod", name, "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if json.Unmarshal(raw, &pod) != nil {
		t.Fatal("invalid workload Pod")
	}
	var allocated int64
	for _, container := range pod.Spec.Containers {
		q := container.Resources.Limits["nvidia.com/gpu"]
		allocated += q.Value()
	}
	r.Measured["gpuCount"] = allocated
	r.Measured["workloadPodUID"] = pod.UID
	r.Measured["node"] = pod.Spec.NodeName
	if allocated != 1 || pod.Spec.NodeName == "" {
		t.Fatal("one simulated GPU was not assigned")
	}
	admin, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"cozy-ai", "tenant-aiprov", "tenant-aicust1", "tenant-aicust2"} {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		pods, err := admin.CoreV1().Pods(tenant).List(ctx, metav1.ListOptions{})
		c()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pods.Items {
			if p.Name == name || p.Labels["ai.aenix.io/gpupod"] == f.name {
				t.Error("customer workload found in management", tenant, p.Name)
			}
		}
	}
}

func volumePersistence(t *testing.T, r *result) {
	volume := createCR(t, "tenant-aicust1", "networkvolumes", "NetworkVolume", map[string]any{"size": "1Gi"})
	f := gpuFixture(t, "tenant-aicust1", volume.name)
	f.phase("Running")
	volumeObject := volume.phase("Bound")
	claim, _, _ := unstructured.NestedString(volumeObject.Object, "status", "claimName")
	if claim == "" {
		t.Fatal("volume claim name missing")
	}
	marker := fmt.Sprintf("acceptance-%d", time.Now().UnixNano())
	f.exec("sh", "-ec", "printf '%s' \"$1\" > /workspace/e2e-marker; sync", "sh", marker)
	sum := sha256.Sum256([]byte(marker))
	r.Measured["markerSHA256"] = hex.EncodeToString(sum[:])
	first := f.get()
	ns, _, _ := unstructured.NestedString(first.Object, "status", "workload", "namespace")
	name, _, _ := unstructured.NestedString(first.Object, "status", "podName")
	f.patch(map[string]any{"suspended": true})
	f.phase("Stopped")
	stopped := time.Now().UTC()
	db := usageDB(t)
	poll(t, "closed GPU and continuing storage intervals", 2*time.Minute, func() bool {
		var gpu, storage int
		err := db.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE product='gpu-pod' AND namespace=$2 AND object_name=$3 AND end_at IS NOT NULL AND charged_until=end_at), count(*) FILTER (WHERE product='volume' AND end_at IS NULL AND checkpoint_at>$4) FROM usage_intervals WHERE tenant=$1 AND (object_name=$3 OR object_name=$5)`, f.tenant, ns, name, stopped, claim).Scan(&gpu, &storage)
		return err == nil && gpu > 0 && storage > 0
	})
	var before string
	if err := db.QueryRow(context.Background(), `SELECT coalesce(sum(charged_amount),0)::text FROM usage_intervals WHERE tenant=$1 AND namespace=$2 AND object_name=$3 AND product='gpu-pod'`, f.tenant, ns, name).Scan(&before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(21 * time.Second)
	var after string
	if err := db.QueryRow(context.Background(), `SELECT coalesce(sum(charged_amount),0)::text FROM usage_intervals WHERE tenant=$1 AND namespace=$2 AND object_name=$3 AND product='gpu-pod'`, f.tenant, ns, name).Scan(&after); err != nil {
		t.Fatal(err)
	}
	r.Measured["stoppedChargeBefore"] = before
	r.Measured["stoppedChargeAfter"] = after
	if before != after {
		t.Error("GPU charged while stopped")
	}
	f.patch(map[string]any{"suspended": false})
	f.phase("Running")
	if string(f.exec("cat", "/workspace/e2e-marker")) != marker {
		t.Error("persistent marker changed after resume")
	}
}

func tenantIsolation(t *testing.T, r *result) {
	for _, source := range []string{"tenant-aicust1", "tenant-aicust2"} {
		t.Run(source, func(t *testing.T) {
			networkIsolation(t, r, source)
			target := "tenant-aicust1"
			if source == target {
				target = "tenant-aicust2"
			}
			volume := createCR(t, target, "networkvolumes", "NetworkVolume", map[string]any{"size": "1Gi"})
			for _, role := range []string{"tenant-admin", "tenant-viewer", "tenant-developer"} {
				cfg := realIdentity(t, source, role)
				ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
				defer c()
				_, err := resourceClient(t, cfg, target, "networkvolumes").Get(ctx, volume.name, metav1.GetOptions{})
				if !apierrors.IsForbidden(err) {
					t.Errorf("foreign volume %s: expected 403", role)
				}
				k, err := kubernetes.NewForConfig(cfg)
				if err != nil {
					t.Fatal(err)
				}
				_, err = k.CoreV1().Secrets(target).Get(ctx, "computeplane-cluster-admin-kubeconfig", metav1.GetOptions{})
				if !apierrors.IsForbidden(err) {
					t.Errorf("foreign ComputePlane credentials %s: expected 403", role)
				}
				_, err = k.CoreV1().Secrets(source).Get(ctx, "computeplane-cluster-admin-kubeconfig", metav1.GetOptions{})
				if !apierrors.IsForbidden(err) {
					t.Errorf("own ComputePlane administrative credentials %s: expected 403", role)
				}
			}
		})
	}
}

func init() {
	drivers["C1"] = placement
	drivers["C3"] = volumePersistence
	drivers["C4"] = tenantIsolation
}
