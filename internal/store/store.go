package store

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/tym83/cozyai/internal/usage"
)

// Common errors of the repositories.
var (
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned for idempotent writes whose key already exists
	// with different content.
	ErrConflict = errors.New("conflict")
	// ErrQueueFull is returned by Jobs.Enqueue when the tenant's open-job
	// limit is reached.
	ErrQueueFull = errors.New("queue full")
	// ErrLeaseLost is returned when a worker acts on a job whose lease it no
	// longer holds.
	ErrLeaseLost = errors.New("lease lost")
)

// Decimal is a money amount as a decimal string ("12.500000000"). Money is
// never a float; use math/big or a decimal library to compute.
type Decimal string

// NotifyChannelAPIKeys is the LISTEN/NOTIFY channel that carries changed
// api_keys ids.
const NotifyChannelAPIKeys = "cozyai_api_keys"

// APIKey is a gateway key record. The plaintext key is never stored.
type APIKey struct {
	AgentPolicy    string
	ID             string
	Prefix         string
	HMAC           []byte
	HMACKeyID      string
	Name           string
	OwnerKind      string // "user" or "service"
	Owner          string
	Tenant         string
	Org            string
	Tier           string
	Project        string
	Component      string
	AISystem       string
	AllowedModels  []string
	RPMLimit       *int32
	TPMLimit       *int64
	MaxConcurrency *int32
	Budget         *Decimal
	BudgetPeriod   string
	AllowedCIDRs   []netip.Prefix
	ExpiresAt      *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	RevokedAt      *time.Time
	// Source is KeySourceAPI or KeySourceGitOps.
	Source string
	// K8sRef is "<namespace>/<name>/<uid>" of the APIKey object for
	// KeySourceGitOps keys.
	K8sRef string
}

// Key sources. GitOps keys are written only by the controller from APIKey
// objects; the admin API refuses to modify them (409).
const (
	KeySourceAPI    = "api"
	KeySourceGitOps = "gitops"
)

// Usable reports whether the key may authenticate a request at now.
func (k APIKey) Usable(now time.Time) bool {
	return k.RevokedAt == nil && (k.ExpiresAt == nil || now.Before(*k.ExpiresAt))
}

// APIKeys is written by the gateway admin API (source api) and by the
// controller's APIKey reconciler (source gitops); the gateway reads it.
type APIKeys interface {
	Create(ctx context.Context, k APIKey) error
	// UpsertGitOps creates or updates the projection of an APIKey object by
	// K8sRef. HMAC is set only on create or when an external secret rotates.
	UpsertGitOps(ctx context.Context, k APIKey) error
	// GetByHMAC looks up an unrevoked or revoked key; callers check Usable.
	GetByHMAC(ctx context.Context, hmac []byte) (APIKey, error)
	Get(ctx context.Context, id string) (APIKey, error)
	ListByTenant(ctx context.Context, tenant string) ([]APIKey, error)
	// ListChangedSince returns keys updated after t for the 30 s resync.
	ListChangedSince(ctx context.Context, t time.Time) ([]APIKey, error)
	Revoke(ctx context.Context, id string, at time.Time) error
	// Listen calls fn with the id of every changed key until ctx ends.
	Listen(ctx context.Context, fn func(id string)) error
}

// UsageEvents is owned by the gateway (writes) and the meter (reads).
type UsageEvents interface {
	// InsertBatch inserts events idempotently by request id and returns how
	// many were new.
	InsertBatch(ctx context.Context, events []usage.TokenUsage) (inserted int, err error)
	// ListAfter pages events by (inserted_at, request_id) for export.
	ListAfter(ctx context.Context, after Watermark, limit int) ([]usage.TokenUsage, Watermark, error)
}

// Intervals is owned by the meter; the meter agent writes through the
// meter's ingest API, never directly.
type Intervals interface {
	// Upsert records a state of an interval. A state with a lower sequence
	// than the stored one is ignored; a closed interval is never reopened.
	Upsert(ctx context.Context, iv usage.IntervalUsage) error
	// ListOpen returns open intervals of a workload cluster, for
	// reconciliation after agent restarts and node loss.
	ListOpen(ctx context.Context, workloadCluster string) ([]usage.IntervalUsage, error)
	ListAfter(ctx context.Context, after Watermark, limit int) ([]usage.IntervalUsage, Watermark, error)
}

// BalanceUpdateKind classifies ledger entries.
type BalanceUpdateKind string

const (
	BalanceTopUp      BalanceUpdateKind = "topup"
	BalanceAdjustment BalanceUpdateKind = "adjustment"
	BalanceRefund     BalanceUpdateKind = "refund"
	BalanceCharge     BalanceUpdateKind = "charge"
)

// BalanceUpdate is one ledger entry; charges are negative.
type BalanceUpdate struct {
	IdempotencyKey string            `json:"idempotencyKey"`
	Tenant         string            `json:"tenant"`
	Kind           BalanceUpdateKind `json:"kind"`
	Amount         Decimal           `json:"amount"`
	Currency       string            `json:"currency"`
	Source         string            `json:"source"`
	Reference      string            `json:"reference"`
	CreatedAt      time.Time         `json:"createdAt"`
}

// Balance is a tenant's prepaid account.
type Balance struct {
	Tenant      string    `json:"tenant"`
	Currency    string    `json:"currency"`
	Balance     Decimal   `json:"balance"`
	CreditLimit Decimal   `json:"creditLimit"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Balances is owned by the meter. Apply is idempotent: replaying an
// idempotency key with the same content is a no-op, with different content
// ErrConflict.
type Balances interface {
	Get(ctx context.Context, tenant string) (Balance, error)
	SetCreditLimit(ctx context.Context, tenant, currency string, limit Decimal) error
	Apply(ctx context.Context, u BalanceUpdate) (Balance, error)
	ListUpdates(ctx context.Context, tenant string, from, to time.Time) ([]BalanceUpdate, error)
}

// Watermark is an export position: rows strictly after (At, ID).
type Watermark struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}

// ExportStream names an exported stream.
type ExportStream string

const (
	StreamTokens    ExportStream = "tokens"
	StreamIntervals ExportStream = "intervals"
	StreamBalance   ExportStream = "balance"
)

// Watermarks is owned by the meter's exporters.
type Watermarks interface {
	Get(ctx context.Context, consumer string, stream ExportStream) (Watermark, error)
	// Advance moves the watermark forward only; a lower value is ignored.
	Advance(ctx context.Context, consumer string, stream ExportStream, w Watermark) error
}
