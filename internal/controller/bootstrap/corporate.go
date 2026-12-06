package bootstrap

import (
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tym83/cozyai/internal/security"
)

// Flux post-rendering enforces trust on the pinned upstream chart contracts,
// including older meter-agent charts that do not understand hardening values.
// Strategic merge preserves each chart's args, credentials, mounts and env.
func corporatePatches(chart string, values map[string]any, policy security.WorkloadPolicy) ([]any, error) {
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("apply security policy: %w", err)
	}
	if chart != meterAgentChart && policy.BundleFile == "" && policy.HTTPProxy == "" && policy.HTTPSProxy == "" && !policy.PrivateOnly {
		return nil, nil
	}
	kind, name, container := "Deployment", ".*-controller-manager", "manager"
	switch chart {
	case sandboxChart:
		name, container = "agent-sandbox-controller", "agent-sandbox-controller"
	case meterAgentChart:
		kind, name, container = "StatefulSet", meterAgentRelease, "agent"
	case spegelChart:
		kind, name, container = "DaemonSet", "", "registry"
	}
	containerSpec := map[string]any{nameField: container}
	pod := map[string]any{"containers": []any{containerSpec}}
	if chart == spegelChart {
		// The pinned chart has one optional configuration init container.
		add, found, _ := unstructured.NestedBool(values, spegelChart, "containerdMirrorAdd")
		if !found || add {
			pod["initContainers"] = []any{map[string]any{nameField: "configuration"}}
		}
	}
	if chart == meterAgentChart {
		pod["securityContext"] = map[string]any{"runAsNonRoot": true, "runAsUser": int64(65532), "runAsGroup": int64(65532), "fsGroup": int64(65532), "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
		containerSpec["securityContext"] = map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}}
	}
	patch := &unstructured.Unstructured{Object: map[string]any{apiVersionField: "apps/v1", kindField: kind, "metadata": map[string]any{nameField: "corporate-policy"}, specField: map[string]any{"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"ai.aenix.io/managed": corporateManagedValue}}, specField: pod}}}}
	if _, err := policy.Mutate(patch); err != nil {
		return nil, fmt.Errorf("render corporate policy patch: %w", err)
	}
	data, err := json.Marshal(patch.Object)
	if err != nil {
		return nil, fmt.Errorf("render corporate policy patch: %w", err)
	}
	target := map[string]any{"group": "apps", "version": "v1", kindField: kind}
	if name != "" {
		target[nameField] = name
	} else {
		target["labelSelector"] = "app.kubernetes.io/component=spegel"
	}
	return []any{map[string]any{"target": target, "patch": string(data)}}, nil
}
