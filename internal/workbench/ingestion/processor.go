package ingestion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/connectors"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

// Source must verify effective permissions and the current immutable revision on
// every Authorize call. connectors.S3 implements this contract.
type Source interface {
	Fetch(context.Context, string, string) (connectors.Snapshot, error)
	Authorize(context.Context, string, string) (rag.ACL, error)
}
type ParseInput struct {
	Attempt, Format, SHA256 string
	Bytes                   []byte
}

// IsolatedParser receives no source credential, ACL, tenant group or user token.
// The returned stream must belong to a completed sandbox Job; Close must clean
// up its owned staging resources, including when the caller rejects the result.
type IsolatedParser interface {
	Parse(context.Context, ParseInput) (io.ReadCloser, error)
}
type JobQueue interface {
	Claim(context.Context) (Job, error)
	Check(context.Context, Job) error
	Finish(context.Context, Job, bool) error
}
type Binding struct {
	// Revision binds current source settings and credential/configuration versions.
	Revision        string
	AISystem        string
	KnowledgeName   string
	ChunkCharacters int
	Source          Source
	Parser          IsolatedParser
	Embedder        rag.Embedder
	Index           rag.Writer
}

// AuditSink must durably append metadata before reporting success.
type AuditSink interface{ Append(audit.Event) error }

type Processor struct {
	Audit  AuditSink
	Tenant string
	Queue  JobQueue
	// Resolve reads current trusted Kubernetes configuration, not job payloads.
	Resolve func(context.Context, Job) (Binding, error)
}

var ErrProcessing = errors.New("source synchronization failed")

// Once processes one durable claim. Error values intentionally contain no source
// response, parser text or credentials. A failed attempt remains retryable.
func (p Processor) Once(ctx context.Context) (claimed bool, err error) {
	if p.Tenant == "" || p.Queue == nil || p.Resolve == nil || p.Audit == nil {
		return false, ErrProcessing
	}
	started := time.Now()
	job, e := p.Queue.Claim(ctx)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, ErrProcessing
	}
	ctx, cancel := context.WithDeadline(ctx, started.Add(LeaseDuration-30*time.Second))
	defer cancel()
	success := false
	defer func() {
		// Cancellation must not renew the claim. A short independent context can
		// record failure while the original lease still belongs to this worker.
		finishCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if e := p.Queue.Finish(finishCtx, job, success); e != nil {
			err = ErrProcessing
		}
	}()
	if job.Tenant != p.Tenant {
		return true, ErrProcessing
	}
	b, e := p.Resolve(ctx, job)
	if e != nil || b.Revision == "" || b.KnowledgeName == "" || b.Source == nil || b.Parser == nil || b.Embedder == nil || b.Index == nil || b.ChunkCharacters < 128 || b.ChunkCharacters > 8192 {
		return true, ErrProcessing
	}
	record := ingestionAudit{sink: p.Audit, job: job, aiSystem: b.AISystem}
	defer func() {
		if !success {
			if e := record.append("failed"); e != nil {
				err = ErrProcessing
			}
		}
	}()
	if e = record.append("source-read"); e != nil {
		return true, ErrProcessing
	}
	configurationCurrent := func() error {
		current, e := p.Resolve(ctx, job)
		if e != nil || current.Revision != b.Revision || current.KnowledgeName != b.KnowledgeName || current.AISystem != b.AISystem || ctx.Err() != nil {
			return ErrProcessing
		}
		return nil
	}
	if e = configurationCurrent(); e != nil {
		return true, ErrProcessing
	}
	if e = p.Queue.Check(ctx, job); e != nil {
		return true, ErrProcessing
	}
	snapshot, e := b.Source.Fetch(ctx, job.Document, job.Revision)
	if e != nil || snapshot.Revision != job.Revision || !sameDocument(snapshot.ACL, p.Tenant, b.KnowledgeName, job.Document) {
		return true, ErrProcessing
	}
	var result []byte
	if len(snapshot.Bytes) > 0 && len(snapshot.ACL.Groups) > 0 {
		if len(snapshot.Bytes) > connectors.MaxSourceBytes {
			return true, ErrProcessing
		}
		digest := sha256.Sum256(snapshot.Bytes)
		if snapshot.SHA256 != hex.EncodeToString(digest[:]) {
			return true, ErrProcessing
		}
		if e = p.Queue.Check(ctx, job); e != nil {
			return true, ErrProcessing
		}
		output, e := b.Parser.Parse(ctx, ParseInput{Attempt: job.Attempt, Format: snapshot.Format, SHA256: snapshot.SHA256, Bytes: snapshot.Bytes})
		if e != nil || output == nil {
			return true, ErrProcessing
		}
		// Close is deliberate here, not after embedding: no staging volume lives
		// longer than needed. Oversized or broken output still triggers cleanup.
		result, e = io.ReadAll(io.LimitReader(output, parser.MaxResultBytes+1))
		closeErr := output.Close()
		if e != nil || closeErr != nil || len(result) > parser.MaxResultBytes {
			return true, ErrProcessing
		}
	}
	if e = p.Queue.Check(ctx, job); e != nil {
		return true, ErrProcessing
	}

	if e = configurationCurrent(); e != nil {
		return true, ErrProcessing
	}
	acl, e := b.Source.Authorize(ctx, job.Document, job.Revision)
	if e != nil || !sameDocument(acl, p.Tenant, b.KnowledgeName, job.Document) || !fresh(acl) {
		return true, ErrProcessing
	}
	// Source-local keys are not globally unique within a knowledge collection.
	// Bind the derived document to this connector before parsing/indexing it.
	acl.Document = indexedDocument(job)
	writer := fencedWriter{audit: &record, queue: p.Queue, job: job, source: b.Source, index: b.Index, acl: acl, current: configurationCurrent}
	if len(acl.Groups) == 0 {
		if e = writer.Revoke(ctx, p.Tenant, b.KnowledgeName, acl.Document); e != nil {
			return true, ErrProcessing
		}
	} else {
		// A previously empty grant becoming readable needs a new fetch, not an
		// empty successful index replacement.
		if len(result) == 0 {
			return true, ErrProcessing
		}
		document, e := parser.ReadResult(bytes.NewReader(result), job.Attempt, snapshot.SHA256, acl, time.Now().UTC())
		if e != nil {
			return true, ErrProcessing
		}
		if e = rag.Ingest(ctx, document, b.ChunkCharacters, b.Embedder, writer, time.Now); e != nil {
			return true, ErrProcessing
		}
	}
	if e = record.append("processed"); e != nil {
		return true, ErrProcessing
	}
	success = true
	return true, nil
}
func sameDocument(a rag.ACL, tenant, kb, document string) bool {
	return a.Tenant == tenant && a.KnowledgeBase == kb && a.Document == document
}
func fresh(a rag.ACL) bool {
	now := time.Now()
	return !a.CheckedAt.After(now) && a.CheckedAt.After(now.Add(-rag.MaxACLAge))
}

type fencedWriter struct {
	audit   *ingestionAudit
	current func() error
	queue   JobQueue
	job     Job
	source  Source
	index   rag.Writer
	acl     rag.ACL
}

func (w fencedWriter) Revoke(ctx context.Context, tenant, kb, doc string) error {
	if err := w.audit.append("replace"); err != nil {
		return ErrProcessing
	}
	if err := w.current(); err != nil {
		return err
	}
	if !sameDocument(w.acl, tenant, kb, doc) {
		return ErrProcessing
	}
	if err := w.queue.Check(ctx, w.job); err != nil {
		return err
	}
	return w.index.Revoke(ctx, tenant, kb, doc)
}
func (w fencedWriter) Upsert(ctx context.Context, chunks []rag.Chunk, vectors [][]float64, now time.Time) error {
	if err := w.audit.append("upsert"); err != nil {
		return ErrProcessing
	}
	if err := w.current(); err != nil {
		return err
	}
	if err := w.queue.Check(ctx, w.job); err != nil {
		return err
	}
	current, err := w.source.Authorize(ctx, w.job.Document, w.job.Revision)
	if err != nil || !fresh(current) || !sameDocument(current, w.acl.Tenant, w.acl.KnowledgeBase, w.job.Document) {
		return ErrProcessing
	}
	oldGroups := slices.Clone(w.acl.Groups)
	newGroups := slices.Clone(current.Groups)
	slices.Sort(oldGroups)
	slices.Sort(newGroups)
	if !slices.Equal(oldGroups, newGroups) {
		_ = w.Revoke(ctx, w.acl.Tenant, w.acl.KnowledgeBase, w.acl.Document)
		return ErrProcessing
	}
	if err = w.queue.Check(ctx, w.job); err != nil {
		return err
	}
	if err = w.current(); err != nil {
		return err
	}
	// Do not substitute current.CheckedAt: embedding/retries cannot refresh the
	// timestamp attached to the document being committed.
	return w.index.Upsert(ctx, chunks, vectors, now)
}
