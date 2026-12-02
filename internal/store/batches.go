package store

import (
	"context"
	"encoding/json"
	"time"
)

// File is an uploaded or generated file of the batch API. Content is set
// for inline storage, Ref for object storage; exactly one of them.
type File struct {
	ID        string
	Tenant    string
	KeyID     string
	Purpose   string // batch, batch_output, batch_errors
	Filename  string
	Bytes     int64
	SHA256    string
	Content   []byte
	Ref       string
	CreatedAt time.Time
	ExpiresAt *time.Time
}

// BatchStatus follows the OpenAI batch lifecycle.
type BatchStatus string

const (
	BatchValidating BatchStatus = "validating"
	BatchFailed     BatchStatus = "failed"
	BatchInProgress BatchStatus = "in_progress"
	BatchFinalizing BatchStatus = "finalizing"
	BatchCompleted  BatchStatus = "completed"
	BatchExpired    BatchStatus = "expired"
	BatchCancelling BatchStatus = "cancelling"
	BatchCancelled  BatchStatus = "cancelled"
)

// Batch is a batch envelope.
type Batch struct {
	ID               string
	Tenant           string
	KeyID            string
	Attribution      json.RawMessage
	Endpoint         string
	InputFileID      string
	CompletionWindow string
	QueueID          string
	Status           BatchStatus
	Total            int
	Completed        int
	Failed           int
	OutputFileID     string
	ErrorFileID      string
	Errors           json.RawMessage
	Metadata         json.RawMessage
	CreatedAt        time.Time
	InProgressAt     *time.Time
	FinalizingAt     *time.Time
	CompletedAt      *time.Time
	FailedAt         *time.Time
	CancellingAt     *time.Time
	CancelledAt      *time.Time
	ExpiresAt        time.Time
}

// BatchResult is the outcome of one batch request line.
type BatchResult struct {
	BatchID    string
	Line       int
	CustomID   string
	StatusCode int
	Body       json.RawMessage
	Error      json.RawMessage
	RequestID  string
}

// Files is owned by the gateway.
type Files interface {
	CreateFile(ctx context.Context, f File) error
	// GetFile returns a file that is not deleted, with inline content.
	GetFile(ctx context.Context, tenant, id string) (File, error)
	ListFiles(ctx context.Context, tenant, purpose string, limit int) ([]File, error)
	DeleteFile(ctx context.Context, tenant, id string) error
}

// Batches is owned by the gateway.
type Batches interface {
	CreateBatch(ctx context.Context, b Batch) error
	GetBatch(ctx context.Context, tenant, id string) (Batch, error)
	ListBatches(ctx context.Context, tenant string, after string, limit int) ([]Batch, error)
	// ListOpen returns batches in progress, finalizing or cancelling.
	ListOpen(ctx context.Context) ([]Batch, error)
	// SetStatus moves a batch to status and stamps the matching time; it
	// refuses (ErrConflict) to leave a terminal status.
	SetStatus(ctx context.Context, id string, status BatchStatus, at time.Time) error
	// RecordResult stores one line result and bumps completed or failed. A
	// replayed line is ignored and returns false.
	RecordResult(ctx context.Context, r BatchResult) (bool, error)
	// Results returns all results in line order.
	Results(ctx context.Context, batchID string) ([]BatchResult, error)
	// Finish sets output and error files and a terminal status.
	Finish(ctx context.Context, id string, status BatchStatus, outputFileID, errorFileID string, at time.Time) error
}

// Terminal reports whether no further transition is possible.
func (s BatchStatus) Terminal() bool {
	switch s {
	case BatchFailed, BatchCompleted, BatchExpired, BatchCancelled:
		return true
	}
	return false
}
