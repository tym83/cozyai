package bootstrap

import (
	"encoding/json"

	"github.com/tym83/cozyai/internal/security"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Flux post-rendering enforces trust on the pinned upstream chart contracts,
// including older meter-agent charts that do not understand hardening values.
// Strategic merge preserves each chart's args, credentials, mounts and env.
func corporatePatches(chart string, values map[string]any, policy security.WorkloadPolicy) ([]any, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if chart != "meter-agent" && policy.BundleFile == "" && policy.HTTPProxy == "" && policy.HTTPSProxy == "" && !policy.PrivateOnly {
		return nil, nil
	}
	kind, name, container := "Deployment", ".*-controller-manager", "manager"
	switch chart {
	case "agent-sandbox":
		name, container = "agent-sandbox-controller", "agent-sandbox-controller"
	case "meter-agent":
		kind, name, container = "StatefulSet", "cozyai-meter-agent", "agent"
	case "spegel":
		kind, name, container = "DaemonSet", "", "registry"
	}
	pod := map[string]any{"containers": []any{map[string]any{"name": container}}}
	if chart == "spegel" {
		// The pinned chart has one optional configuration init container.
		add, found, _ := unstructured.NestedBool(values, "spegel", "containerdMirrorAdd")
		if !found || add {
			pod["initContainers"] = []any{map[string]any{"name": "configuration"}}
		}
	}
	if chart == "meter-agent" {
		pod["securityContext"] = map[string]any{"runAsNonRoot": true, "runAsUser": int64(65532), "runAsGroup": int64(65532), "fsGroup": int64(65532), "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
		pod["containers"].([]any)[0].(map[string]any)["securityContext"] = map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}}
	}
	patch := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": kind, "metadata": map[string]any{"name": "corporate-policy"}, "spec": map[string]any{"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"ai.aenix.io/managed": "true"}}, "spec": pod}}}}
	if _, err := policy.Mutate(patch); err != nil {
		return nil, err
	}
	data, err := json.Marshal(patch.Object)
	if err != nil {
		return nil, err
	}
	target := map[string]any{"group": "apps", "version": "v1", "kind": kind}
	if name != "" {
		target["name"] = name
	} else {
		target["labelSelector"] = "app.kubernetes.io/component=spegel"
	}
	return []any{map[string]any{"target": target, "patch": string(data)}}, nil
}
