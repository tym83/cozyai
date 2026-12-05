// Package rag implements the authorization boundary for knowledge retrieval.
// Principals must come from verified identity tokens, never request JSON.
package rag

import (
	"errors"
	"slices"
	"time"
)

// MaxACLAge is a hard ceiling, including a failed or stalled connector. The
// safety margin leaves time for in-flight requests within the 15 minute SLO.
const (
	MaxACLAge = 14 * time.Minute
	// MaxRequestDuration bounds exposure during an authenticated retrieval request.
	MaxRequestDuration = 30 * time.Second
)

// ErrDenied rejects unauthorized or expired source access.
var ErrDenied = errors.New("knowledge access denied")

// Principal contains freshly verified, transitively expanded Keycloak groups.
// ValidUntil is bounded by both token expiry and the identity refresh deadline.
type Principal struct {
	Tenant     string
	Subject    string
	Groups     []string
	ValidUntil time.Time
}

// ACL is copied from authoritative source permissions on every chunk. Empty
// groups deny everyone. A connector must not renew CheckedAt from a cached ACL.
type ACL struct {
	Tenant        string    `json:"tenant"`
	KnowledgeBase string    `json:"knowledge_base"`
	Document      string    `json:"document"`
	Groups        []string  `json:"groups"`
	CheckedAt     time.Time `json:"checked_at"`
}

func (p Principal) valid(now time.Time) bool {
	return p.Tenant != "" && p.Subject != "" && len(p.Groups) > 0 && p.ValidUntil.After(now.Add(MaxRequestDuration))
}

// Authorize also protects history, citations and traces. Call immediately
// before exposing content, using current ACLs, not the ACL saved with history.
func Authorize(p Principal, kb string, acl ACL, now time.Time) error {
	if !p.valid(now) || kb == "" || acl.Tenant != p.Tenant || acl.KnowledgeBase != kb || acl.Document == "" || acl.CheckedAt.After(now) || !acl.CheckedAt.After(now.Add(-MaxACLAge)) {
		return ErrDenied
	}
	for _, group := range p.Groups {
		if group != "" && slices.Contains(acl.Groups, group) {
			return nil
		}
	}
	return ErrDenied
}

// Filter returns Qdrant's mandatory prefilter. No caller-supplied filter can
// replace these predicates. ACL timestamps are integer Unix milliseconds.
func Filter(p Principal, kb string, now time.Time) (map[string]any, error) {
	if !p.valid(now) || kb == "" {
		return nil, ErrDenied
	}
	groups := make([]string, 0, len(p.Groups))
	for _, g := range p.Groups {
		if g != "" {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return nil, ErrDenied
	}
	match := func(key string, value any) any {
		return map[string]any{filterKeyField: key, matchField: map[string]any{"value": value}}
	}
	return map[string]any{"must": []any{
		match("tenant", p.Tenant), match("knowledge_base", kb),
		map[string]any{filterKeyField: "groups", matchField: map[string]any{"any": groups}},
		map[string]any{filterKeyField: "acl_checked_at", "range": map[string]any{"gt": now.Add(-MaxACLAge).UnixMilli(), "lte": now.UnixMilli()}},
	}}, nil
}
