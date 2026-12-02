package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGBatches implements Files and Batches on the platform Postgres.
type PGBatches struct {
	pool *pgxpool.Pool
}

// NewPGBatches returns the Postgres file and batch repository.
func NewPGBatches(pool *pgxpool.Pool) *PGBatches { return &PGBatches{pool: pool} }

var (
	_ Files   = (*PGBatches)(nil)
	_ Batches = (*PGBatches)(nil)
)

func gatewayNullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// CreateFile stores a file record (and inline content).
func (s *PGBatches) CreateFile(ctx context.Context, f File) error {
	var content any
	if f.Ref == "" {
		if f.Content == nil {
			f.Content = []byte{}
		}
		content = f.Content
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO gateway_files (id, tenant, key_id, purpose, filename, bytes, sha256, content, ref, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		f.ID, f.Tenant, f.KeyID, f.Purpose, f.Filename, f.Bytes, f.SHA256, content, gatewayNullableString(f.Ref), f.ExpiresAt)
	return mapUnique(err)
}

const fileColumns = `id, tenant, key_id, purpose, filename, bytes, sha256, content, coalesce(ref, ''), created_at, expires_at`

func scanFile(row pgx.Row) (File, error) {
	var f File
	err := row.Scan(&f.ID, &f.Tenant, &f.KeyID, &f.Purpose, &f.Filename, &f.Bytes, &f.SHA256, &f.Content, &f.Ref, &f.CreatedAt, &f.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, ErrNotFound
	}
	return f, err
}

// GetFile returns a live file of the tenant.
func (s *PGBatches) GetFile(ctx context.Context, tenant, id string) (File, error) {
	return scanFile(s.pool.QueryRow(ctx, `SELECT `+fileColumns+` FROM gateway_files WHERE tenant = $1 AND id = $2 AND deleted_at IS NULL`, tenant, id))
}

// ListFiles lists live files of the tenant without content, newest first.
func (s *PGBatches) ListFiles(ctx context.Context, tenant, purpose string, limit int) ([]File, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, tenant, key_id, purpose, filename, bytes, sha256, NULL::bytea, coalesce(ref, ''), created_at, expires_at
		FROM gateway_files WHERE tenant = $1 AND deleted_at IS NULL AND ($2 = '' OR purpose = $2) ORDER BY created_at DESC, id LIMIT $3`,
		tenant, purpose, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFile marks a file deleted and drops inline content.
func (s *PGBatches) DeleteFile(ctx context.Context, tenant, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE gateway_files SET deleted_at = now(), content = CASE WHEN ref IS NULL THEN ''::bytea END
		WHERE tenant = $1 AND id = $2 AND deleted_at IS NULL`, tenant, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateBatch inserts a batch envelope.
func (s *PGBatches) CreateBatch(ctx context.Context, b Batch) error {
	attr := b.Attribution
	if len(attr) == 0 {
		attr = json.RawMessage(`{}`)
	}
	meta := b.Metadata
	if len(meta) == 0 {
		meta = json.RawMessage(`{}`)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO gateway_batches (id, tenant, key_id, attribution, endpoint, input_file_id, completion_window,
		queue_id, status, total, errors, metadata, created_at, in_progress_at, failed_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		b.ID, b.Tenant, b.KeyID, string(attr), b.Endpoint, b.InputFileID, b.CompletionWindow, b.QueueID, string(b.Status), b.Total,
		nullJSON(b.Errors), string(meta), b.CreatedAt, b.InProgressAt, b.FailedAt, b.ExpiresAt)
	return mapUnique(err)
}

const batchColumns = `id, tenant, key_id, attribution, endpoint, input_file_id, completion_window, queue_id, status, total, completed,
	failed, coalesce(output_file_id, ''), coalesce(error_file_id, ''), errors, metadata, created_at, in_progress_at, finalizing_at,
	completed_at, failed_at, cancelling_at, cancelled_at, expires_at`

func scanBatch(row pgx.Row) (Batch, error) {
	var b Batch
	var attr, errs, meta []byte
	var status string
	err := row.Scan(&b.ID, &b.Tenant, &b.KeyID, &attr, &b.Endpoint, &b.InputFileID, &b.CompletionWindow, &b.QueueID, &status, &b.Total,
		&b.Completed, &b.Failed, &b.OutputFileID, &b.ErrorFileID, &errs, &meta, &b.CreatedAt, &b.InProgressAt, &b.FinalizingAt,
		&b.CompletedAt, &b.FailedAt, &b.CancellingAt, &b.CancelledAt, &b.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Batch{}, ErrNotFound
	}
	b.Status = BatchStatus(status)
	b.Attribution, b.Errors, b.Metadata = attr, errs, meta
	return b, err
}

// GetBatch returns a batch of the tenant.
func (s *PGBatches) GetBatch(ctx context.Context, tenant, id string) (Batch, error) {
	return scanBatch(s.pool.QueryRow(ctx, `SELECT `+batchColumns+` FROM gateway_batches WHERE tenant = $1 AND id = $2`, tenant, id))
}

func (s *PGBatches) listBatches(ctx context.Context, q string, args ...any) ([]Batch, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Batch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListBatches pages the tenant's batches newest first, after the batch id
// "after" when set.
func (s *PGBatches) ListBatches(ctx context.Context, tenant, after string, limit int) ([]Batch, error) {
	return s.listBatches(ctx, `SELECT `+batchColumns+` FROM gateway_batches WHERE tenant = $1
		AND ($2 = '' OR (created_at, id) < (SELECT created_at, id FROM gateway_batches WHERE id = $2))
		ORDER BY created_at DESC, id DESC LIMIT $3`, tenant, after, limit)
}

// ListOpen returns batches the runner still has to drive.
func (s *PGBatches) ListOpen(ctx context.Context) ([]Batch, error) {
	return s.listBatches(ctx, `SELECT `+batchColumns+` FROM gateway_batches WHERE status IN ('in_progress', 'finalizing', 'cancelling') ORDER BY created_at`)
}

func statusTimeColumn(s BatchStatus) string {
	switch s {
	case BatchInProgress:
		return "in_progress_at"
	case BatchFinalizing:
		return "finalizing_at"
	case BatchCompleted:
		return "completed_at"
	case BatchFailed:
		return "failed_at"
	case BatchCancelling:
		return "cancelling_at"
	case BatchCancelled:
		return "cancelled_at"
	case BatchExpired:
		return "completed_at"
	}
	return ""
}

// SetStatus moves a non-terminal batch to status.
func (s *PGBatches) SetStatus(ctx context.Context, id string, status BatchStatus, at time.Time) error {
	col := statusTimeColumn(status)
	if col == "" {
		return errors.New("unknown batch status " + string(status))
	}
	tag, err := s.pool.Exec(ctx, `UPDATE gateway_batches SET status = $2, `+col+` = coalesce(`+col+`, $3)
		WHERE id = $1 AND status NOT IN ('failed', 'completed', 'expired', 'cancelled')`, id, string(status), at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// RecordResult stores a line result once and counts it.
func (s *PGBatches) RecordResult(ctx context.Context, r BatchResult) (bool, error) {
	var recorded bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO gateway_batch_results (batch_id, line, custom_id, status_code, body, error, request_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (batch_id, line) DO NOTHING`,
			r.BatchID, r.Line, r.CustomID, r.StatusCode, nullJSON(r.Body), nullJSON(r.Error), r.RequestID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		recorded = true
		col := "completed"
		if r.StatusCode < 200 || r.StatusCode > 299 || len(r.Error) > 0 {
			col = "failed"
		}
		_, err = tx.Exec(ctx, `UPDATE gateway_batches SET `+col+` = `+col+` + 1 WHERE id = $1`, r.BatchID)
		return err
	})
	return recorded, err
}

// Results returns a batch's results in line order.
func (s *PGBatches) Results(ctx context.Context, batchID string) ([]BatchResult, error) {
	rows, err := s.pool.Query(ctx, `SELECT batch_id, line, custom_id, status_code, body, error, request_id
		FROM gateway_batch_results WHERE batch_id = $1 ORDER BY line`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BatchResult
	for rows.Next() {
		var r BatchResult
		var body, e []byte
		if err := rows.Scan(&r.BatchID, &r.Line, &r.CustomID, &r.StatusCode, &body, &e, &r.RequestID); err != nil {
			return nil, err
		}
		r.Body, r.Error = body, e
		out = append(out, r)
	}
	return out, rows.Err()
}

// Finish records output files and a terminal status.
func (s *PGBatches) Finish(ctx context.Context, id string, status BatchStatus, outputFileID, errorFileID string, at time.Time) error {
	if !status.Terminal() {
		return errors.New("finish needs a terminal status")
	}
	col := statusTimeColumn(status)
	tag, err := s.pool.Exec(ctx, `UPDATE gateway_batches SET status = $2, output_file_id = $3, error_file_id = $4, `+col+` = coalesce(`+col+`, $5)
		WHERE id = $1 AND status NOT IN ('failed', 'completed', 'expired', 'cancelled')`, id, string(status), gatewayNullableString(outputFileID), gatewayNullableString(errorFileID), at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}
