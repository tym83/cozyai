package ingestion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

// ParseInput contains only the isolated parser input and its integrity binding.
type ParseInput struct {
	Attempt, Format, SHA256 string
	Bytes                   []byte
}

// IsolatedParser receives no source credential, ACL, tenant group or user token.
// The returned stream must belong to successful isolated parser execution; Close must clean
// up its owned staging resources, including when the caller rejects the result.
type IsolatedParser interface {
	Parse(context.Context, ParseInput) (io.ReadCloser, error)
}

// JobQueue leases and acknowledges durable ingestion attempts.
type JobQueue interface {
	Claim(context.Context) (Job, error)
	Check(context.Context, Job) error
	Finish(context.Context, Job, bool) error
}

// Binding supplies trusted current source, parser, embedding and index dependencies.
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

// Processor executes one source synchronization under a durable lease.
type Processor struct {
	Audit  AuditSink
	Tenant string
	Queue  JobQueue
	// Resolve reads current trusted Kubernetes configuration, not job payloads.
	Resolve func(context.Context, Job) (Binding, error)
}

// ErrProcessing is a content-free synchronization failure.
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
		if !success && record.append("failed") != nil {
			err = ErrProcessing
		}
	}()
	if p.synchronize(ctx, job, b, &record) != nil {
		return true, ErrProcessing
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
		return fmt.Errorf("processor: check: %w", err)
	}
	if operationErr := w.index.Revoke(ctx, tenant, kb, doc); operationErr != nil {
		return fmt.Errorf("processor: revoke: %w", operationErr)
	}
	return nil
}

func (w fencedWriter) Upsert(ctx context.Context, chunks []rag.Chunk, vectors [][]float64, now time.Time) error {
	if err := w.audit.append("upsert"); err != nil {
		return ErrProcessing
	}
	if err := w.current(); err != nil {
		return err
	}
	if err := w.queue.Check(ctx, w.job); err != nil {
		return fmt.Errorf("processor: check: %w", err)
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
		return fmt.Errorf("processor: check: %w", err)
	}
	if err = w.current(); err != nil {
		return err
	}
	// Do not substitute current.CheckedAt: embedding/retries cannot refresh the
	// timestamp attached to the document being committed.
	if operationErr := w.index.Upsert(ctx, chunks, vectors, now); operationErr != nil {
		return fmt.Errorf("processor: upsert: %w", operationErr)
	}
	return nil
}

func (p Processor) current(ctx context.Context, job Job, b Binding) error {
	current, e := p.Resolve(ctx, job)
	if e != nil || current.Revision != b.Revision || current.KnowledgeName != b.KnowledgeName || current.AISystem != b.AISystem || ctx.Err() != nil {
		return ErrProcessing
	}
	return nil
}

func (p Processor) synchronize(ctx context.Context, job Job, b Binding, record *ingestionAudit) error {
	if record.append("source-read") != nil {
		return ErrProcessing
	}
	configurationCurrent := func() error { return p.current(ctx, job, b) }
	if configurationCurrent() != nil || p.Queue.Check(ctx, job) != nil {
		return ErrProcessing
	}
	snapshot, result, e := p.parseSource(ctx, job, b)
	if e != nil || p.Queue.Check(ctx, job) != nil || configurationCurrent() != nil {
		return ErrProcessing
	}
	acl, e := b.Source.Authorize(ctx, job.Document, job.Revision)
	if e != nil || !sameDocument(acl, p.Tenant, b.KnowledgeName, job.Document) || !fresh(acl) {
		return ErrProcessing
	}
	// Source-local keys cannot collide with another connector in the same collection.
	acl.Document = indexedDocument(job)
	writer := fencedWriter{audit: record, queue: p.Queue, job: job, source: b.Source, index: b.Index, acl: acl, current: configurationCurrent}
	return writer.writeResult(ctx, result, snapshot.SHA256, b)
}

func (p Processor) parseSource(ctx context.Context, job Job, b Binding) (connectors.Snapshot, []byte, error) {
	snapshot, e := b.Source.Fetch(ctx, job.Document, job.Revision)
	if e != nil || snapshot.Revision != job.Revision || !sameDocument(snapshot.ACL, p.Tenant, b.KnowledgeName, job.Document) {
		return snapshot, nil, ErrProcessing
	}
	if len(snapshot.Bytes) == 0 || len(snapshot.ACL.Groups) == 0 {
		return snapshot, nil, nil
	}
	if len(snapshot.Bytes) > connectors.MaxSourceBytes {
		return snapshot, nil, ErrProcessing
	}
	digest := sha256.Sum256(snapshot.Bytes)
	if snapshot.SHA256 != hex.EncodeToString(digest[:]) || p.Queue.Check(ctx, job) != nil {
		return snapshot, nil, ErrProcessing
	}
	output, e := b.Parser.Parse(ctx, ParseInput{Attempt: job.Attempt, Format: snapshot.Format, SHA256: snapshot.SHA256, Bytes: snapshot.Bytes})
	if e != nil || output == nil {
		return snapshot, nil, ErrProcessing
	}
	// Close before embedding; malformed/oversized results still release staging.
	result, e := io.ReadAll(io.LimitReader(output, parser.MaxResultBytes+1))
	closeErr := output.Close()
	if e != nil || closeErr != nil || len(result) > parser.MaxResultBytes {
		return snapshot, nil, ErrProcessing
	}
	return snapshot, result, nil
}

func (w fencedWriter) writeResult(ctx context.Context, result []byte, digest string, b Binding) error {
	if len(w.acl.Groups) == 0 {
		if w.Revoke(ctx, w.acl.Tenant, w.acl.KnowledgeBase, w.acl.Document) != nil {
			return ErrProcessing
		}
		return nil
	}
	// A previously empty grant becoming readable requires a new source fetch.
	if len(result) == 0 {
		return ErrProcessing
	}
	document, e := parser.ReadResult(bytes.NewReader(result), w.job.Attempt, digest, w.acl, time.Now().UTC())
	if e != nil {
		return ErrProcessing
	}
	if rag.Ingest(ctx, document, b.ChunkCharacters, b.Embedder, w, time.Now) != nil {
		return ErrProcessing
	}
	return nil
}
