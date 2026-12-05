package sandbox

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestAgentSandboxAPIGroups(t *testing.T) {
	for _, tc := range []struct{ kind, group string }{
		{"Sandbox", "agents.x-k8s.io"},
		{"SandboxClaim", "extensions.agents.x-k8s.io"},
		{"SandboxTemplate", "extensions.agents.x-k8s.io"},
		{"SandboxWarmPool", "extensions.agents.x-k8s.io"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			for _, gvk := range []schema.GroupVersionKind{
				Object(tc.kind, "tenant-a", "test").GroupVersionKind(),
				List(tc.kind).GroupVersionKind(),
			} {
				if gvk.Group != tc.group || gvk.Version != "v1beta1" {
					t.Fatalf("%s uses %s/%s; want %s/v1beta1", gvk.Kind, gvk.Group, gvk.Version, tc.group)
				}
			}
		})
	}
}
