package rag

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAuthorization(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	principal := Principal{Tenant: "bank-a", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Minute)}
	acl := ACL{Tenant: "bank-a", KnowledgeBase: "policies", Document: "doc", Groups: []string{"risk"}, CheckedAt: now}
	for _, tc := range []struct {
		name   string
		change func(*Principal, *ACL)
		denied bool
	}{
		{"authorized", func(*Principal, *ACL) {}, false},
		{"tenant", func(p *Principal, a *ACL) { p.Tenant = "bank-b" }, true},
		{"group", func(p *Principal, a *ACL) { p.Groups = []string{"retail"} }, true},
		{"empty ACL", func(p *Principal, a *ACL) { a.Groups = nil }, true},
		{"knowledge base", func(p *Principal, a *ACL) { a.KnowledgeBase = "other" }, true},
		{"expired", func(p *Principal, a *ACL) { a.CheckedAt = now.Add(-MaxACLAge) }, true},
		{"future", func(p *Principal, a *ACL) { a.CheckedAt = now.Add(time.Second) }, true},
		{"identity expiring during request", func(p *Principal, a *ACL) { p.ValidUntil = now.Add(MaxRequestDuration) }, true},
		{"anonymous", func(p *Principal, a *ACL) { p.Subject = "" }, true},
		{"empty group", func(p *Principal, a *ACL) { p.Groups = []string{""}; a.Groups = []string{""} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := principal, acl
			tc.change(&p, &a)
			if got := Authorize(p, "policies", a, now); (got != nil) != tc.denied {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestFilterIsMandatoryAndFresh(t *testing.T) {
	now := time.Now().UTC()
	p := Principal{Tenant: "a", Subject: "u", Groups: []string{"risk", "nested"}, ValidUntil: now.Add(time.Hour)}
	f, err := Filter(p, "kb", now)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f)
	for _, key := range []string{`"tenant"`, `"knowledge_base"`, `"groups"`, `"acl_checked_at"`, `"gt"`, `"lte"`} {
		if !strings.Contains(string(b), key) {
			t.Fatal(string(b))
		}
	}
	if len(f["must"].([]any)) != 4 {
		t.Fatal(f)
	}
	p.Groups = nil
	if _, err = Filter(p, "kb", now); err == nil {
		t.Fatal("empty groups allowed")
	}
}

func TestRevocationDeadlineDuringConnectorOutage(t *testing.T) {
	now := time.Now().UTC()
	p := Principal{Tenant: "a", Subject: "u", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}
	acl := ACL{Tenant: "a", KnowledgeBase: "kb", Document: "d", Groups: p.Groups, CheckedAt: now}
	// No successful synchronization follows a revocation at time zero.
	for seconds := 0; seconds <= 900; seconds++ {
		err := Authorize(p, "kb", acl, now.Add(time.Duration(seconds)*time.Second))
		if seconds >= 840 && err == nil {
			t.Fatalf("stale grant at %ds", seconds)
		}
	}
}
