// Package history binds encrypted saved answers to their owner, system and
// complete source provenance. It is a server-side boundary, not a client API.
package history

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

const (
	maxRecordBytes = 1 << 20
	modeOff        = "off"
	modeHashed     = "hashed"
	modeEncrypted  = "encrypted-full"
)

var (
	// ErrDenied refuses access without returning any saved content.
	ErrDenied = errors.New("history access denied")
	// ErrUnavailable hides sensitive backend failures and releases no content.
	ErrUnavailable = errors.New("history unavailable")
	// ErrInvalid rejects an entry before storage.
	ErrInvalid = errors.New("invalid history entry")
)

// Backend must atomically persist each record and its audit event, reject ID
// reuse, enforce retention/key tombstones and audit decryption before returning.
// contentlog.Store implements this contract with PostgreSQL and OpenBao transit.
type Backend interface {
	WriteRecord(context.Context, contentlog.System, contentlog.Record) error
	Read(context.Context, contentlog.Authorizer, string, string, string, string) ([]byte, error)
	CheckRecord(context.Context, string, string, string) error
	AuditSource(context.Context, string, string, string, string, string) error
}

// Sources checks current knowledge configuration and complete source evidence
// across all replicas, honoring the context deadline without caching decisions.
type Sources interface {
	AuthorizeReferences(context.Context, rag.Principal, string, []rag.Reference, func() time.Time) error
}

// Journal must be constructed by trusted server wiring. Policy re-reads the
// Kubernetes-owned system policy, including current UID, mode and retention.
// Sources must route to the correct organization/knowledge-base index and use
// all-replica checks. Principals come only from freshly verified identity tokens.
type Journal struct {
	Store   Backend
	Grants  contentlog.Authorizer
	Sources Sources
	Policy  func(context.Context) (contentlog.System, error)
	Now     func() time.Time
}

// Entry comes from the trusted generation pipeline. References MUST include
// every generation input, including uncited chunks. A browser-supplied entry or
// reference subset is not a permissible writer. Empty provenance means a plain
// chat answer that used no retrieved sources, never unknown provenance.
type Entry struct {
	Question      string          `json:"question"`
	Answer        string          `json:"answer"`
	Citations     []string        `json:"citations,omitempty"`
	KnowledgeBase string          `json:"knowledge_base,omitempty"`
	References    []rag.Reference `json:"references,omitempty"`
}

// Receipt is returned only after persistence and release checks. Off has no ID.
type Receipt struct {
	ID   string `json:"id,omitempty"`
	Mode string `json:"mode"`
}

type envelope struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Tenant    string `json:"tenant"`
	Owner     string `json:"owner"`
	SystemUID string `json:"system_uid"`
	Entry     Entry  `json:"entry"`
}

func (j *Journal) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

func (j *Journal) policy(ctx context.Context, p rag.Principal) (contentlog.System, error) {
	if j.Store == nil || j.Policy == nil || ctx.Err() != nil {
		return contentlog.System{}, ErrUnavailable
	}
	if len(p.Subject) > 8192 || len(p.Tenant) > 253 || !utf8.ValidString(p.Subject) || !utf8.ValidString(p.Tenant) {
		return contentlog.System{}, ErrDenied
	}
	if _, err := rag.Filter(p, "history", j.now()); err != nil {
		return contentlog.System{}, ErrDenied
	}
	sys, err := j.Policy(ctx)
	if err != nil || ctx.Err() != nil || sys.UID == "" || sys.Name == "" || sys.Tenant != p.Tenant ||
		(sys.Mode != modeOff && sys.Mode != modeHashed && sys.Mode != modeEncrypted) ||
		(sys.Mode != modeOff && (sys.Retention < 24*time.Hour || sys.Retention > 10*366*24*time.Hour)) {
		return contentlog.System{}, ErrUnavailable
	}
	return sys, nil
}

func validEntry(e Entry) bool {
	if e.Question == "" || e.Answer == "" || len(e.Question) > 64<<10 || len(e.Answer) > 256<<10 ||
		!utf8.ValidString(e.Question) || !utf8.ValidString(e.Answer) {
		return false
	}
	if e.KnowledgeBase == "" {
		return len(e.References) == 0 && len(e.Citations) == 0
	}
	if len(validation.IsDNS1123Subdomain(e.KnowledgeBase)) != 0 || len(e.References) == 0 || len(e.References) > 100 {
		return false
	}
	seen := make(map[string]bool, len(e.References))
	for _, ref := range e.References {
		digest, err := hex.DecodeString(ref.SHA256)
		if ref.ID == "" || len(ref.ID) > 128 || !utf8.ValidString(ref.ID) || seen[ref.ID] ||
			ref.Document == "" || len(ref.Document) > 2048 || !utf8.ValidString(ref.Document) ||
			err != nil || len(digest) != 32 || hex.EncodeToString(digest) != ref.SHA256 {
			return false
		}
		seen[ref.ID] = true
	}
	if len(e.Citations) > len(e.References) {
		return false
	}
	cited := make(map[string]bool, len(e.Citations))
	for _, id := range e.Citations {
		if !seen[id] || cited[id] {
			return false
		}
		cited[id] = true
	}
	return true
}

func (j *Journal) sources(ctx context.Context, p rag.Principal, e Entry) error {
	if e.KnowledgeBase == "" {
		return nil
	}
	if j.Sources == nil {
		return ErrUnavailable
	}
	if err := j.Sources.AuthorizeReferences(ctx, p, e.KnowledgeBase, e.References, j.now); err != nil {
		if errors.Is(err, rag.ErrDenied) {
			return ErrDenied
		}
		return ErrUnavailable
	}
	return nil
}

// Save acknowledges only after durable persistence and a second policy/source
// check. A failed acknowledgement can leave a retained encrypted/hash record;
// it never grants access or promises exactly-once generation. Off stores no body.
func (j *Journal) Save(ctx context.Context, p rag.Principal, entry Entry) (Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, rag.MaxRequestDuration)
	defer cancel()
	p.Groups = append([]string(nil), p.Groups...)
	if !validEntry(entry) {
		return Receipt{}, ErrInvalid
	}
	// Do not retain a caller's mutable provenance slice across I/O.
	entry.References = append([]rag.Reference(nil), entry.References...)
	entry.Citations = append([]string(nil), entry.Citations...)
	sys, err := j.policy(ctx, p)
	if err != nil {
		return Receipt{}, err
	}
	if err = j.sources(ctx, p, entry); err != nil {
		return Receipt{}, err
	}
	id := uuid.NewString()
	body, err := json.Marshal(envelope{Version: 1, ID: id, Tenant: p.Tenant, Owner: p.Subject, SystemUID: sys.UID, Entry: entry})
	if err != nil || len(body) > maxRecordBytes {
		return Receipt{}, ErrInvalid
	}
	if sys.Mode == modeOff {
		body = nil
	}
	err = j.Store.WriteRecord(ctx, sys, contentlog.Record{ID: id, Phase: "workbench.history", Action: "history.saved", Actor: p.Subject, Source: "cozyai.workbench", Resource: sys.UID + "/" + id, Body: body})
	if err != nil {
		return Receipt{}, ErrUnavailable
	}
	if err = j.sources(ctx, p, entry); err != nil {
		return Receipt{}, err
	}
	current, err := j.policy(ctx, p)
	if err != nil || current != sys {
		return Receipt{}, ErrUnavailable
	}
	if sys.Mode == modeOff {
		id = ""
	}
	return Receipt{ID: id, Mode: sys.Mode}, nil
}

type scopedGrant struct {
	authorizer contentlog.Authorizer
	principal  rag.Principal
	system     contentlog.System
	request    string
	now        func() time.Time
}

func (s scopedGrant) Authorize(ctx context.Context, actor, tenant, request string) (contentlog.Grant, error) {
	if s.authorizer == nil || actor != s.principal.Subject || tenant != s.principal.Tenant || request != s.request || ctx.Err() != nil {
		return contentlog.Grant{}, ErrDenied
	}
	grant, err := s.authorizer.Authorize(ctx, actor, tenant, request)
	if err != nil || grant.Actor != actor || grant.Tenant != tenant || grant.RequestID != request ||
		grant.SystemUID != s.system.UID || !grant.Expires.After(s.now().Add(rag.MaxRequestDuration)) {
		return contentlog.Grant{}, ErrDenied
	}
	return grant, nil
}

// Read accepts only a record ID and an approval reference, never caller-provided
// owner, policy or source references. It buffers the result until grant, owner,
// complete current source ACLs, durable audit and current policy all pass.
func (j *Journal) Read(ctx context.Context, p rag.Principal, id, request string) (Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, rag.MaxRequestDuration)
	defer cancel()
	p.Groups = append([]string(nil), p.Groups...)
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id || request == "" || len(request) > 1024 {
		return Entry{}, ErrDenied
	}
	sys, err := j.policy(ctx, p)
	if err != nil {
		return Entry{}, err
	}
	if sys.Mode != modeEncrypted {
		return Entry{}, ErrDenied
	}
	grant := scopedGrant{authorizer: j.Grants, principal: p, system: sys, request: request, now: j.now}
	// Check independently of the backend contract, including before any decrypt.
	if _, err = grant.Authorize(ctx, p.Subject, p.Tenant, request); err != nil {
		return Entry{}, ErrDenied
	}
	body, err := j.Store.Read(ctx, grant, p.Subject, p.Tenant, id, request)
	if err != nil || len(body) > maxRecordBytes {
		return Entry{}, ErrUnavailable
	}
	defer clear(body)
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var saved envelope
	if decoder.Decode(&saved) != nil {
		return Entry{}, ErrUnavailable
	}
	var extra any
	if !errors.Is(decoder.Decode(&extra), io.EOF) || saved.Version != 1 || saved.ID != id ||
		saved.Tenant != p.Tenant || saved.Owner != p.Subject || saved.SystemUID != sys.UID || !validEntry(saved.Entry) {
		return Entry{}, ErrDenied
	}
	if err = j.sources(ctx, p, saved.Entry); err != nil {
		return Entry{}, err
	}
	if j.Store.AuditSource(ctx, "cozyai.workbench", "history.read", p.Subject, p.Tenant, sys.UID+"/"+request+"/"+id) != nil {
		return Entry{}, ErrUnavailable
	}
	// Both audit and transit calls can block: recheck every release condition.
	if err = j.sources(ctx, p, saved.Entry); err != nil {
		return Entry{}, err
	}
	current, err := j.policy(ctx, p)
	if err != nil || current != sys {
		return Entry{}, ErrUnavailable
	}
	if _, err = grant.Authorize(ctx, p.Subject, p.Tenant, request); err != nil || ctx.Err() != nil {
		return Entry{}, ErrDenied
	}
	if j.Store.CheckRecord(ctx, p.Tenant, sys.UID, id) != nil || ctx.Err() != nil {
		return Entry{}, ErrUnavailable
	}
	return saved.Entry, nil
}
