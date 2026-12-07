package history

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

type grantFunc func(context.Context, string, string, string) (contentlog.Grant, error)

func (f grantFunc) Authorize(c context.Context, a, b, d string) (contentlog.Grant, error) {
	return f(c, a, b, d)
}

type sourceFunc func(context.Context, rag.Principal, string, []rag.Reference, func() time.Time) error

func (f sourceFunc) AuthorizeReferences(c context.Context, p rag.Principal, k string, r []rag.Reference, n func() time.Time) error {
	return f(c, p, k, r, n)
}

type memory struct {
	records                map[string][]byte
	writes                 []contentlog.Record
	reads, audits          int
	afterWrite, afterAudit func()
	auditErr               error
}

func (m *memory) WriteRecord(_ context.Context, sys contentlog.System, r contentlog.Record) error {
	if _, ok := m.records[r.ID]; ok {
		return errors.New("duplicate")
	}
	m.writes = append(m.writes, r)
	if sys.Mode == "encrypted-full" {
		m.records[r.ID] = append([]byte(nil), r.Body...)
	}
	if m.afterWrite != nil {
		m.afterWrite()
	}
	return nil
}
func (m *memory) Read(ctx context.Context, a contentlog.Authorizer, actor, tenant, id, req string) ([]byte, error) {
	m.reads++
	if _, err := a.Authorize(ctx, actor, tenant, req); err != nil {
		return nil, err
	}
	b, ok := m.records[id]
	if !ok {
		return nil, errors.New("absent")
	}
	return append([]byte(nil), b...), nil
}
func (m *memory) CheckRecord(_ context.Context, _, _, id string) error {
	if _, ok := m.records[id]; !ok {
		return ErrUnavailable
	}
	return nil
}
func (m *memory) AuditSource(_ context.Context, source, action, actor, tenant, resource string) error {
	m.audits++
	if m.afterAudit != nil {
		m.afterAudit()
	}
	return m.auditErr
}
func fixture() (*Journal, *memory, rag.Principal, Entry) {
	now := time.Now()
	p := rag.Principal{Tenant: "tenant-bank", Subject: "alice", Groups: []string{"research"}, ValidUntil: now.Add(time.Hour)}
	m := &memory{records: map[string][]byte{}}
	j := &Journal{Store: m, Now: func() time.Time { return now }, Policy: func(context.Context) (contentlog.System, error) {
		return contentlog.System{UID: "system-uid", Tenant: p.Tenant, Name: "research", Mode: "encrypted-full", Retention: 183 * 24 * time.Hour}, nil
	}}
	j.Grants = grantFunc(func(_ context.Context, a, b, r string) (contentlog.Grant, error) {
		return contentlog.Grant{Actor: a, Tenant: b, RequestID: r, SystemUID: "system-uid", Expires: now.Add(time.Hour)}, nil
	})
	j.Sources = sourceFunc(func(context.Context, rag.Principal, string, []rag.Reference, func() time.Time) error { return nil })
	e := Entry{Question: "sensitive fixture question", Answer: "sensitive fixture answer", KnowledgeBase: "research", References: []rag.Reference{{ID: "cited", Document: "doc-a", SHA256: strings.Repeat("a", 64)}, {ID: "uncited", Document: "doc-b", SHA256: strings.Repeat("b", 64)}}}
	return j, m, p, e
}
func save(t *testing.T, j *Journal, p rag.Principal, e Entry) Receipt {
	t.Helper()
	r, err := j.Save(t.Context(), p, e)
	if err != nil || r.ID == "" {
		t.Fatal(r, err)
	}
	return r
}
func denied(t *testing.T, j *Journal, p rag.Principal, id string, want error) {
	t.Helper()
	e, err := j.Read(t.Context(), p, id, "approval")
	if !errors.Is(err, want) || !reflect.DeepEqual(e, Entry{}) {
		t.Fatalf("wanted empty denied response: %v", err)
	}
	if strings.Contains(err.Error(), "sensitive") {
		t.Fatal("content leaked in error")
	}
}

func TestHistoryOwnershipProvenanceAndAudit(t *testing.T) {
	j, m, p, e := fixture()
	var calls int
	j.Sources = sourceFunc(func(_ context.Context, got rag.Principal, kb string, refs []rag.Reference, _ func() time.Time) error {
		calls++
		if got.Subject != p.Subject || kb != e.KnowledgeBase || !reflect.DeepEqual(refs, e.References) {
			t.Fatal("incomplete provenance")
		}
		return nil
	})
	r := save(t, j, p, e)
	got, err := j.Read(t.Context(), p, r.ID, "approval")
	if err != nil || !reflect.DeepEqual(got, e) || calls != 4 || m.audits != 1 {
		t.Fatal("read boundary", err, calls, m.audits)
	}
	if m.writes[0].Actor != p.Subject || m.writes[0].Source != "cozyai.workbench" {
		t.Fatal("writer identity missing")
	}
	other := p
	other.Subject = "bob"
	denied(t, j, other, r.ID, ErrDenied)
	if calls != 4 {
		t.Fatal("other owner reached source authorization")
	}
}

func TestHistoryTamperedBindingsAndUnboundedRecords(t *testing.T) {
	for _, field := range []string{"owner", "tenant", "id", "system_uid", "version", "references", "unknown", "trailing", "oversize"} {
		t.Run(field, func(t *testing.T) {
			j, m, p, e := fixture()
			r := save(t, j, p, e)
			var saved envelope
			if err := json.Unmarshal(m.records[r.ID], &saved); err != nil {
				t.Fatal(err)
			}
			switch field {
			case "owner":
				saved.Owner = "bob"
			case "tenant":
				saved.Tenant = "other"
			case "id":
				saved.ID = uuid.NewString()
			case "system_uid":
				saved.SystemUID = "other"
			case "version":
				saved.Version = 2
			case "references":
				saved.Entry.References = nil
			}
			body, _ := json.Marshal(saved)
			want := ErrDenied
			switch field {
			case "unknown":
				body = append(body[:len(body)-1], []byte(`,"extra":true}`)...)
				want = ErrUnavailable
			case "trailing":
				body = append(body, []byte(` {}`)...)
			case "oversize":
				body = []byte(strings.Repeat("x", maxRecordBytes+1))
				want = ErrUnavailable
			}
			m.records[r.ID] = body
			denied(t, j, p, r.ID, want)
		})
	}
}

func TestHistoryRechecksAfterDurableAudit(t *testing.T) {
	for _, change := range []string{"source", "grant", "policy", "identity", "audit", "deadline", "record"} {
		t.Run(change, func(t *testing.T) {
			j, m, p, e := fixture()
			r := save(t, j, p, e)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			revoked, grantRevoked := false, false
			originalGrant := j.Grants
			j.Grants = grantFunc(func(c context.Context, a, b, r string) (contentlog.Grant, error) {
				if grantRevoked {
					return contentlog.Grant{}, ErrDenied
				}
				return originalGrant.Authorize(c, a, b, r)
			})
			j.Sources = sourceFunc(func(context.Context, rag.Principal, string, []rag.Reference, func() time.Time) error {
				if revoked {
					return rag.ErrDenied
				}
				return nil
			})
			m.afterAudit = func() {
				switch change {
				case "source":
					revoked = true
				case "grant":
					grantRevoked = true
				case "policy":
					j.Policy = func(context.Context) (contentlog.System, error) { return contentlog.System{}, ErrUnavailable }
				case "identity":
					j.Now = func() time.Time { return p.ValidUntil }
				case "audit":
					m.auditErr = errors.New("audit unavailable")
				case "deadline":
					cancel()
				case "record":
					delete(m.records, r.ID)
				}
			}
			got, err := j.Read(ctx, p, r.ID, "approval")
			if err == nil || !reflect.DeepEqual(got, Entry{}) {
				t.Fatal("released after permission change")
			}
		})
	}
}

func TestHistoryGrantScopeBeforeDecryption(t *testing.T) {
	for _, field := range []string{"actor", "tenant", "system", "request", "expiry", "expiry-buffer", "missing"} {
		t.Run(field, func(t *testing.T) {
			j, m, p, e := fixture()
			r := save(t, j, p, e)
			j.Grants = grantFunc(func(_ context.Context, a, b, r string) (contentlog.Grant, error) {
				g := contentlog.Grant{Actor: a, Tenant: b, RequestID: r, SystemUID: "system-uid", Expires: j.now().Add(time.Hour)}
				switch field {
				case "actor":
					g.Actor = "bob"
				case "tenant":
					g.Tenant = "other"
				case "system":
					g.SystemUID = "other"
				case "request":
					g.RequestID = "other"
				case "expiry":
					g.Expires = j.now()
				case "expiry-buffer":
					g.Expires = j.now().Add(rag.MaxRequestDuration)
				case "missing":
					return g, ErrDenied
				}
				return g, nil
			})
			denied(t, j, p, r.ID, ErrDenied)
			if m.reads != 0 {
				t.Fatal("unauthorized decryption")
			}
		})
	}
}

func TestHistoryModesAndInvalidEntries(t *testing.T) {
	for _, mode := range []string{"off", "hashed"} {
		t.Run(mode, func(t *testing.T) {
			j, m, p, e := fixture()
			sys, _ := j.Policy(t.Context())
			sys.Mode = mode
			j.Policy = func(context.Context) (contentlog.System, error) { return sys, nil }
			r, err := j.Save(t.Context(), p, e)
			if err != nil || r.Mode != mode {
				t.Fatal(r, err)
			}
			if mode == "off" && (r.ID != "" || len(m.writes[0].Body) != 0) {
				t.Fatal("off retained content")
			}
			denied(t, j, p, uuid.NewString(), ErrDenied)
			if m.reads != 0 {
				t.Fatal("nonencrypted mode decrypted")
			}
		})
	}
	for _, change := range []string{"question", "answer", "large", "utf8", "missing", "duplicate", "digest", "plain-with-sources", "question-large", "envelope", "references"} {
		t.Run(change, func(t *testing.T) {
			j, m, p, e := fixture()
			switch change {
			case "question":
				e.Question = ""
			case "answer":
				e.Answer = ""
			case "large":
				e.Answer = strings.Repeat("x", (256<<10)+1)
			case "utf8":
				e.Answer = string([]byte{255})
			case "missing":
				e.References = nil
			case "duplicate":
				e.References[1] = e.References[0]
			case "digest":
				e.References[0].SHA256 = "bad"
			case "plain-with-sources":
				e.KnowledgeBase = ""
			case "question-large":
				e.Question = strings.Repeat("x", (64<<10)+1)
			case "envelope":
				e.Question = strings.Repeat("\u0001", 64<<10)
				e.Answer = strings.Repeat("\u0001", 256<<10)
			case "references":
				e.References = make([]rag.Reference, 101)
			}
			if _, err := j.Save(t.Context(), p, e); !errors.Is(err, ErrInvalid) || len(m.writes) != 0 {
				t.Fatal("invalid entry stored", err)
			}
		})
	}
}

func TestHistoryPlainChatAndSourceOutage(t *testing.T) {
	j, m, p, e := fixture()
	j.Sources = nil
	if _, err := j.Save(t.Context(), p, e); !errors.Is(err, ErrUnavailable) || len(m.writes) != 0 {
		t.Fatal("retrieved answer accepted without source authority")
	}
	e.KnowledgeBase, e.References = "", nil
	r := save(t, j, p, e)
	got, err := j.Read(t.Context(), p, r.ID, "approval")
	if err != nil || !reflect.DeepEqual(got, e) {
		t.Fatal("plain answer roundtrip", err)
	}
}

func TestHistorySaveCannotAcknowledgeChangedPolicy(t *testing.T) {
	j, m, p, e := fixture()
	m.afterWrite = func() {
		j.Policy = func(context.Context) (contentlog.System, error) { return contentlog.System{}, errors.New("gone") }
	}
	r, err := j.Save(t.Context(), p, e)
	if err == nil || r.ID != "" || len(m.writes) != 1 {
		t.Fatal("acknowledged stale policy")
	}
}
