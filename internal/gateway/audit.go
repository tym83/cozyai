package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// Audit emits the AEP audit-forwarder v1 field order and hash algorithm. Each
// process boot has a distinct stream; the collector must persist its checkpoint.
type Audit struct {
	mu       sync.Mutex
	Writer   io.Writer
	Stream   string
	sequence uint64
	previous string
}
type auditEvent struct {
	RecordedAt   string         `json:"recordedAt"`
	Version      string         `json:"version"`
	Stream       string         `json:"stream"`
	Sequence     uint64         `json:"sequence"`
	ID           string         `json:"id"`
	Time         string         `json:"time"`
	Source       string         `json:"source"`
	Action       string         `json:"action"`
	Actor        string         `json:"actor"`
	Organization string         `json:"organization,omitempty"`
	Resource     string         `json:"resource"`
	Details      map[string]any `json:"details,omitempty"`
	PrevHash     string         `json:"prevHash"`
	Hash         string         `json:"hash"`
}

func (a *Audit) Record(id, action, actor, tenant, resource string, status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	a.sequence++
	e := auditEvent{RecordedAt: now, Version: "aep.audit/v1", Stream: a.Stream, Sequence: a.sequence, ID: id, Time: now, Source: "cozyai.gateway", Action: action, Actor: actor, Organization: tenant, Resource: resource, Details: map[string]any{"status": status}, PrevHash: a.previous}
	b, _ := json.Marshal(e)
	h := sha256.Sum256(b)
	e.Hash = hex.EncodeToString(h[:])
	b, _ = json.Marshal(e)
	if _, err := a.Writer.Write(append(b, '\n')); err == nil {
		a.previous = e.Hash
	}
}
