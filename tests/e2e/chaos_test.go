//go:build e2e

package e2e

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

//go:embed jobs/chaos.py
var chaosScript string

func disposableNode(t *testing.T) (string, corev1.Node) {
	t.Helper()
	d, err := dynamic.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	api := d.Resource(schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "computeplanes"}).Namespace("tenant-aicust1")
	pool := fmt.Sprintf("e2e-%x", time.Now().Unix()%0xffffff)
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"nodeGroups": map[string]any{pool: map[string]any{"minReplicas": int64(1), "maxReplicas": int64(1), "diskSize": "10Gi", "instanceType": "u1.medium", "resources": map[string]any{"cpu": "2", "memory": "4Gi"}, "roles": []any{}}}}})
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	if _, err = api.Patch(ctx, "computeplane", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"nodeGroups": map[string]any{pool: nil}}})
		if _, err := api.Patch(ctx, "computeplane", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Error("disposable node pool removal failed")
		}
	})
	var node corev1.Node
	poll(t, "disposable ComputePlane worker ready", 15*time.Minute, func() bool {
		raw, err := cp("aicust1", nil, "get", "nodes", "-o", "json")
		if err != nil {
			return false
		}
		var nodes corev1.NodeList
		if json.Unmarshal(raw, &nodes) != nil {
			return false
		}
		for _, candidate := range nodes.Items {
			if !containsPool(candidate.Name, pool) {
				continue
			}
			for _, condition := range candidate.Status.Conditions {
				if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
					node = candidate
					return true
				}
			}
		}
		return false
	})
	// All subsequent disruptive operations bind to this new node's name and UID.
	if _, err := cp("aicust1", nil, "cordon", node.Name); err != nil {
		t.Fatal(err)
	}
	return pool, node
}

func containsPool(name, pool string) bool {
	for i := 0; i+len(pool) <= len(name); i++ {
		if name[i:i+len(pool)] == pool {
			return true
		}
	}
	return false
}

func scopedChaosToken(t *testing.T, k kubernetes.Interface, namespace, name string, rules []rbacv1.PolicyRule) string {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	if _, err := k.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.RbacV1().Roles(namespace).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: namespace}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		for _, err := range []error{k.RbacV1().RoleBindings(namespace).Delete(ctx, name, metav1.DeleteOptions{}), k.RbacV1().Roles(namespace).Delete(ctx, name, metav1.DeleteOptions{}), k.CoreV1().ServiceAccounts(namespace).Delete(ctx, name, metav1.DeleteOptions{})} {
			if err != nil {
				t.Error("chaos identity cleanup failed")
			}
		}
	})
	duration := int64(7200)
	token, err := k.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name, &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &duration}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("chaos scoped token unavailable")
	}
	return token.Status.Token
}

func encodedCA(t *testing.T, cfg *rest.Config) string {
	t.Helper()
	data := cfg.CAData
	if len(data) == 0 {
		var err error
		data, err = os.ReadFile(cfg.CAFile)
		if err != nil {
			t.Fatal("API CA unavailable")
		}
	}
	return base64.StdEncoding.EncodeToString(data)
}

func meterChaos(t *testing.T, r *result) {
	// Create a fresh, unschedulable probe so a quiet cluster does not look like
	// disabled audit capture. Require its exact UID in the API-server stream.
	cfg := execTarget(t, "tenant-aicust1")
	probeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	probeNS := fmt.Sprintf("cozyai-e2e-audit-%d", time.Now().UnixNano())
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), time.Minute)
	defer cancelProbe()
	if _, err := probeClient.CoreV1().Namespaces().Create(probeCtx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: probeNS}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := probeClient.CoreV1().Namespaces().Delete(ctx, probeNS, metav1.DeleteOptions{}); err != nil {
			t.Error("audit probe cleanup:", err)
		}
	})
	from := time.Now()
	automount := false
	probe, err := probeClient.CoreV1().Pods(probeNS).Create(probeCtx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-probe"},
		Spec: corev1.PodSpec{
			NodeName: "cozyai-e2e-nonexistent-audit-node", AutomountServiceAccountToken: &automount,
			Containers: []corev1.Container{{Name: "probe", Image: "registry.k8s.io/pause:3.10"}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	evidence := independentLifetimes(t, "tenant-aicust1", from, time.Now())
	r.Measured["preflightAuditObjects"] = len(evidence)
	r.Measured["preflightAuditProbeUID"] = string(probe.UID)
	if observed := evidence[string(probe.UID)]; observed == nil || len(observed.AuditIDs) == 0 {
		t.Fatal("fresh probe UID absent from independent API-server audit capture")
	}
	pool, node := disposableNode(t)
	workload, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ns := "cozyai-e2e-chaos"
	ctx, c := context.WithTimeout(context.Background(), 5*time.Minute)
	defer c()
	if _, err = workload.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{"ai.aenix.io/e2e": "chaos"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal("isolated chaos namespace must not pre-exist")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := workload.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil {
			t.Error("chaos namespace cleanup failed")
		}
	})
	name := fmt.Sprintf("e2e-chaos-%d", time.Now().UnixNano())
	cpToken := scopedChaosToken(t, workload, ns, name, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "delete"}, ResourceNames: []string{"deleted-during-outage", "node-lost"}}, {APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "patch"}, ResourceNames: []string{"clock-evidence"}}, {APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create"}}})
	if _, err = workload.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"nodes"}, ResourceNames: []string{node.Name}, Verbs: []string{"get"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = workload.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		_ = workload.RbacV1().ClusterRoleBindings().Delete(ctx, name, metav1.DeleteOptions{})
		_ = workload.RbacV1().ClusterRoles().Delete(ctx, name, metav1.DeleteOptions{})
	})
	if _, err = workload.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "clock-evidence"}, Data: map[string]string{}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	nodeLabels := map[string]any{"ai.aenix.io/tenant": "tenant-aicust1", "ai.aenix.io/warm": "true", "ai.aenix.io/gpu-class": "h100-sim"}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": nodeLabels}})
	if _, err = workload.CoreV1().Nodes().Patch(ctx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, podName := range []string{"deleted-during-outage", "node-lost"} {
		obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": podName, "namespace": ns, "labels": map[string]any{"ai.aenix.io/managed": "true", "ai.aenix.io/billable": "true", "ai.aenix.io/tenant": "tenant-aicust1", "ai.aenix.io/product": "gpu-pod", "ai.aenix.io/gpu-class": "h100-sim", "ai.aenix.io/capacity-class": "on-demand"}}, "spec": map[string]any{"nodeName": node.Name, "automountServiceAccountToken": false, "restartPolicy": "Never", "containers": []any{map[string]any{"name": "workload", "image": "busybox:1.37", "command": []any{"sleep", "7200"}, "resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi", "nvidia.com/gpu": "1"}, "limits": map[string]any{"cpu": "100m", "memory": "32Mi", "nvidia.com/gpu": "1"}}}}}}}
		raw, _ := json.Marshal(obj)
		if _, err = cp("aicust1", raw, "apply", "--validate=false", "-f", "-"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = cp("aicust1", nil, "-n", ns, "wait", "pod", "--all", "--for=condition=Ready", "--timeout=60s"); err != nil {
		t.Fatal(err)
	}
	managementCfg := managementConfig(t)
	management, err := kubernetes.NewForConfig(managementCfg)
	if err != nil {
		t.Fatal(err)
	}
	token := scopedChaosToken(t, management, "cozy-ai", name, []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}, ResourceNames: []string{"cozyai-meter"}, Verbs: []string{"get", "patch"}}, {APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{"cozyai-meter"}, Verbs: []string{"get"}}})
	deployment, err := management.AppsV1().Deployments("cozy-ai").Get(ctx, "cozyai-meter", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replicas := *deployment.Spec.Replicas
	t.Cleanup(func() {
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"replicas": replicas}})
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if _, err := management.AppsV1().Deployments("cozy-ai").Patch(ctx, "cozyai-meter", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Error("meter recovery failed")
		}
	})
	config := map[string]any{"management": map[string]any{"url": "https://kubernetes.default.svc", "ca": encodedCA(t, managementCfg), "token": token}, "workload": map[string]any{"url": "https://computeplane-cluster.tenant-aicust1.svc:6443", "ca": encodedCA(t, cfg), "token": cpToken}, "namespace": ns, "node": node.Name, "nodeUID": string(node.UID), "pool": pool, "serviceAccount": name}
	started := time.Now().UTC()
	pods, err := workload.CoreV1().Pods(ns).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(pods.Items) != 2 {
		t.Fatal("chaos workload identities unavailable")
	}
	ids := []string{string(node.UID)}
	for _, pod := range pods.Items {
		ids = append(ids, string(pod.UID))
	}
	r.Measured["chaosObjectUIDs"] = ids
	raw := pythonJob(t, r, chaosScript, config, "", 45*time.Minute)
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil {
		t.Fatal("invalid chaos evidence")
	}
	r.Measured["chaos"] = result
	if duration, ok := result["outageSeconds"].(float64); !ok || duration < 180 {
		t.Error("meter outage was shorter than 180 seconds")
	}
	poll(t, "meter recovery", 3*time.Minute, func() bool {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		d, err := management.AppsV1().Deployments("cozy-ai").Get(ctx, "cozyai-meter", metav1.GetOptions{})
		return err == nil && d.Status.ReadyReplicas == replicas
	})
	time.Sleep(30 * time.Second)
	auditDrift(t, r, "tenant-aicust1", started, time.Now().UTC(), false)
}
func init() { drivers["D2"] = meterChaos }
