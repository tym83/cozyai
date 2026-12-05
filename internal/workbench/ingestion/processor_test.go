package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/connectors"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

type queueFixture struct {
	job                     Job
	lost, finished, success bool
}

func (q *queueFixture) Claim(context.Context) (Job, error) { return q.job, nil }
func (q *queueFixture) Check(context.Context, Job) error {
	if q.lost {
		return ErrLeaseLost
	}
	return nil
}
func (q *queueFixture) Finish(_ context.Context, _ Job, ok bool) error {
	q.finished = true
	q.success = ok
	if q.lost {
		return ErrLeaseLost
	}
	return nil
}

type sourceFixture struct {
	fetch func() (connectors.Snapshot, error)
	auth  func() (rag.ACL, error)
}

func (s sourceFixture) Fetch(context.Context, string, string) (connectors.Snapshot, error) {
	return s.fetch()
}
func (s sourceFixture) Authorize(context.Context, string, string) (rag.ACL, error) { return s.auth() }

type parserFunc func(context.Context, ParseInput) (io.ReadCloser, error)

func (f parserFunc) Parse(c context.Context, i ParseInput) (io.ReadCloser, error) { return f(c, i) }

type embedFunc func(context.Context, []string) ([][]float64, error)

func (f embedFunc) Embed(c context.Context, s []string) ([][]float64, error) { return f(c, s) }

type indexFixture struct {
	revokes, upserts int
	chunks           []rag.Chunk
	fail             bool
}

func (i *indexFixture) Revoke(context.Context, string, string, string) error {
	i.revokes++
	if i.fail {
		return errors.New("private storage error")
	}
	return nil
}
func (i *indexFixture) Upsert(_ context.Context, c []rag.Chunk, _ [][]float64, _ time.Time) error {
	i.upserts++
	i.chunks = append(i.chunks, c...)
	return nil
}

type closeFixture struct {
	io.Reader
	closed *bool
}

func (c closeFixture) Close() error { *c.closed = true; return nil }

func TestProcessorPermissionAndLeaseBoundaries(t *testing.T) {
	for _, mode := range []string{"success", "revoked-after-parse", "revoked-during-embedding", "bad-hash", "bad-source-identity", "changed-version", "parser-error", "parser-acl", "index-error", "lease-lost", "config-changed", "authorization-error", "config-during-authorization", "foreign-job", "audit-source", "audit-replace", "audit-upsert", "audit-processed", "audit-config-change"} {
		t.Run(mode, func(t *testing.T) {
			q := &queueFixture{job: Job{Tenant: "tenant-bank", Key: Key{"uid", "source", "doc"}, Revision: "v1", Generation: 1, Attempt: "attempt-1"}}
			if mode == "foreign-job" {
				q.job.Tenant = "tenant-other"
			}
			acl := rag.ACL{Tenant: "tenant-bank", KnowledgeBase: "kb", Document: "doc", Groups: []string{"risk"}, CheckedAt: time.Now().Add(-time.Minute)}
			input := []byte("untrusted document")
			sum := sha256.Sum256(input)
			snap := connectors.Snapshot{Revision: "v1", SHA256: hex.EncodeToString(sum[:]), Format: "md", Bytes: input, ACL: acl}
			if mode == "bad-hash" {
				snap.SHA256 = strings.Repeat("0", 64)
			}
			if mode == "bad-source-identity" {
				snap.ACL.Tenant = "other"
			}
			if mode == "changed-version" {
				snap.Revision = "v2"
			}
			parsed, embedded, authCalls, fetched := 0, 0, 0, 0
			closed := false
			configRevision := "config-v1"
			index := &indexFixture{fail: mode == "index-error"}
			src := sourceFixture{fetch: func() (connectors.Snapshot, error) { fetched++; return snap, nil }, auth: func() (rag.ACL, error) {
				authCalls++
				if mode == "config-during-authorization" && authCalls > 1 {
					configRevision = "config-v2"
				}
				if mode == "authorization-error" {
					return rag.ACL{}, errors.New("private source error")
				}
				current := acl
				if mode == "revoked-after-parse" || mode == "revoked-during-embedding" && embedded > 0 {
					current.Groups = nil
				}
				if authCalls > 1 {
					current.CheckedAt = time.Now()
				}
				return current, nil
			}}
			parser := parserFunc(func(_ context.Context, in ParseInput) (io.ReadCloser, error) {
				parsed++
				if in.Attempt != q.job.Attempt || in.SHA256 != snap.SHA256 || string(in.Bytes) != string(input) {
					t.Fatal("parser identity mismatch")
				}
				if mode == "parser-error" {
					return nil, errors.New("private parser error")
				}
				if mode == "config-changed" {
					configRevision = "config-v2"
				}
				result := map[string]any{"schema": 1, "attempt": in.Attempt, "input_sha256": in.SHA256, "text": "parsed public fixture"}
				if mode == "parser-acl" {
					result["groups"] = []string{"admin"}
				}
				b, _ := json.Marshal(result)
				return closeFixture{Reader: strings.NewReader(string(b)), closed: &closed}, nil
			})
			embed := embedFunc(func(_ context.Context, text []string) ([][]float64, error) {
				embedded++
				if mode == "lease-lost" {
					q.lost = true
				}
				return [][]float64{{1, 2}}, nil
			})
			auditLog := &auditFixture{failAt: map[string]int{"audit-source": 1, "audit-replace": 2, "audit-upsert": 3, "audit-processed": 4}[mode]}
			if mode == "audit-config-change" {
				auditLog.hook = func() {
					if len(auditLog.events) == 2 {
						configRevision = "config-v2"
					}
				}
			}
			p := Processor{Audit: auditLog, Tenant: "tenant-bank", Queue: q, Resolve: func(context.Context, Job) (Binding, error) {
				return Binding{Revision: configRevision, KnowledgeName: "kb", ChunkCharacters: 128, Source: src, Parser: parser, Embedder: embed, Index: index}, nil
			}}
			claimed, err := p.Once(t.Context())
			if !claimed || !q.finished {
				t.Fatal("claim lost without durable finish attempt")
			}
			success := mode == "success" || mode == "revoked-after-parse"
			if success != (err == nil) || q.success != success {
				t.Fatal("incorrect terminal outcome", mode, err, q.success)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("source contents entered error")
			}
			if mode == "audit-source" && fetched != 0 {
				t.Fatal("source read after audit failure")
			}
			if (mode == "audit-replace" || mode == "audit-config-change") && (embedded != 0 || index.revokes != 0) {
				t.Fatal("effect after audit failure/config change")
			}
			rawAudit, _ := json.Marshal(auditLog.events)
			for _, secret := range []string{"untrusted document", "parsed public fixture", "private spool error", "risk"} {
				if strings.Contains(string(rawAudit), secret) {
					t.Fatal("audit contains private data")
				}
			}
			if mode == "success" {
				if index.upserts != 1 || index.revokes != 1 || index.chunks[0].ACL.Document != indexedDocument(q.job) || !index.chunks[0].ACL.CheckedAt.Equal(acl.CheckedAt) {
					t.Fatal("write/ACL timestamp mismatch")
				}
			} else if index.upserts != 0 && mode != "audit-processed" {
				t.Fatal("unauthorized index write")
			}
			if parsed > 0 && mode != "parser-error" && !closed {
				t.Fatal("parser output/staging not closed")
			}
			if mode == "revoked-after-parse" && (index.revokes != 1 || embedded != 0) {
				t.Fatal("revocation spent embedding tokens or failed to remove index")
			}
			if (mode == "bad-hash" || mode == "bad-source-identity" || mode == "changed-version") && parsed != 0 {
				t.Fatal("invalid source entered parser")
			}
		})
	}
}

type auditFixture struct {
	events []audit.Event
	failAt int
	hook   func()
}

func (a *auditFixture) Append(e audit.Event) error {
	a.events = append(a.events, e)
	if a.hook != nil {
		a.hook()
	}
	if a.failAt == len(a.events) {
		return errors.New("private spool error")
	}
	return nil
}

func TestProcessorRequiresAuditBeforeClaim(t *testing.T) {
	q := &queueFixture{}
	p := Processor{Tenant: "bank", Queue: q, Resolve: func(context.Context, Job) (Binding, error) { t.Fatal("resolved without audit"); return Binding{}, nil }}
	claimed, err := p.Once(t.Context())
	if claimed || !errors.Is(err, ErrProcessing) || q.finished {
		t.Fatal("missing audit accepted")
	}
}
