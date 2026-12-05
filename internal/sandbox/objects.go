// Package sandbox defines the shared workload protocol for agent-sandbox v1.0.12.
package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

const (
	WebhookSecret = "cozyai-sandbox-webhook"
	Release       = "v1.0.12"
	PoolUID       = "ai.aenix.io/sandbox-pool-uid"
	TokenHash     = "ai.aenix.io/sandbox-token-hash"
	LastActivity  = "ai.aenix.io/sandbox-last-activity"
	ExpiresAt     = "ai.aenix.io/sandbox-expires-at"
	IdleSeconds   = "ai.aenix.io/sandbox-idle-seconds"
)

func GVK(kind string) schema.GroupVersionKind {
	group := "extensions.agents.x-k8s.io"
	if kind == "Sandbox" || kind == "SandboxList" {
		group = "agents.x-k8s.io"
	}
	return schema.GroupVersionKind{Group: group, Version: "v1beta1", Kind: kind}
}

func Object(kind, ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(GVK(kind))
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func List(kind string) *unstructured.UnstructuredList {
	u := &unstructured.UnstructuredList{}
	u.SetGroupVersionKind(GVK(kind + "List"))
	return u
}
func Name(p *api.SandboxPool) string { return "pool-" + string(p.UID) }

// Hash returns the SHA-256 fingerprint used to identify sandbox tokens.
func Hash(token string) string { h := sha256.Sum256([]byte(token)); return hex.EncodeToString(h[:]) }

func Durations(p *api.SandboxPool) (time.Duration, time.Duration) {
	idle, life := p.Spec.IdleTimeout.Duration, p.Spec.MaxLifetime.Duration
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	if life <= 0 {
		life = 24 * time.Hour
	}
	return idle, life
}

// Resources includes the per-sandbox DNS sidecar in quota and meter admission.
func Resources(p *api.SandboxPool) (int64, int64) {
	cpu, mem := p.Spec.Resources.CPU.MilliValue(), p.Spec.Resources.Memory.Value()
	if cpu == 0 {
		cpu = 1000
	}
	if mem == 0 {
		mem = 2 << 30
	}
	if len(p.Spec.Egress.AllowedDomains) > 0 {
		cpu += 100
		mem += 32 << 20
	}
	return cpu, mem
}
