// Package gwtest provides in-memory fakes of the store repositories the
// gateway uses, for tests and for running the gateway without Postgres.
package gwtest

import (
	"bytes"
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// APIKeys is an in-memory store.APIKeys with LISTEN/NOTIFY semantics.
type APIKeys struct {
	mu        sync.Mutex
	keys      map[string]store.APIKey
	listeners map[int]func(string)
	next      int
	// Down makes every call fail, simulating an unreachable database.
	down bool
	now  func() time.Time
}

// ErrDown is returned by fakes switched off with SetDown.
var ErrDown = &downError{}

type downError struct{}

func (*downError) Error() string { return "database unavailable" }

// NewAPIKeys returns an empty fake.
func NewAPIKeys() *APIKeys {
	return &APIKeys{keys: map[string]store.APIKey{}, listeners: map[int]func(string){}, now: time.Now}
}

// SetDown simulates database unavailability.
func (s *APIKeys) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *APIKeys) notify(id string) {
	fns := make([]func(string), 0, len(s.listeners))
	for _, fn := range s.listeners {
		fns = append(fns, fn)
	}
	go func() {
		for _, fn := range fns {
			fn(id)
		}
	}()
}

// Create implements store.APIKeys.
func (s *APIKeys) Create(_ context.Context, k store.APIKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return ErrDown
	}
	for _, o := range s.keys {
		if o.Prefix == k.Prefix || bytes.Equal(o.HMAC, k.HMAC) {
			return store.ErrConflict
		}
	}
	if _, ok := s.keys[k.ID]; ok {
		return store.ErrConflict
	}
	now := s.now()
	k.CreatedAt, k.UpdatedAt = now, now
	if k.Source == "" {
		k.Source = store.KeySourceAPI
	}
	s.keys[k.ID] = k
	s.notify(k.ID)
	return nil
}

// UpsertGitOps implements store.APIKeys.
func (s *APIKeys) UpsertGitOps(_ context.Context, k store.APIKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return ErrDown
	}
	now := s.now()
	for id, o := range s.keys {
		if o.K8sRef == k.K8sRef && o.Source == store.KeySourceGitOps {
			k.ID = id
			k.CreatedAt = o.CreatedAt
			if len(k.HMAC) == 0 {
				k.HMAC, k.HMACKeyID, k.Prefix = o.HMAC, o.HMACKeyID, o.Prefix
			}
			k.RevokedAt = o.RevokedAt
			k.UpdatedAt = now
			k.Source = store.KeySourceGitOps
			s.keys[id] = k
			s.notify(id)
			return nil
		}
	}
	k.Source = store.KeySourceGitOps
	k.CreatedAt, k.UpdatedAt = now, now
	s.keys[k.ID] = k
	s.notify(k.ID)
	return nil
}

// GetByHMAC implements store.APIKeys.
func (s *APIKeys) GetByHMAC(_ context.Context, h []byte) (store.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return store.APIKey{}, ErrDown
	}
	for _, k := range s.keys {
		if bytes.Equal(k.HMAC, h) {
			return k, nil
		}
	}
	return store.APIKey{}, store.ErrNotFound
}

// Get implements store.APIKeys.
func (s *APIKeys) Get(_ context.Context, id string) (store.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return store.APIKey{}, ErrDown
	}
	k, ok := s.keys[id]
	if !ok {
		return store.APIKey{}, store.ErrNotFound
	}
	return k, nil
}

// ListByTenant implements store.APIKeys.
func (s *APIKeys) ListByTenant(_ context.Context, tenant string) ([]store.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, ErrDown
	}
	var out []store.APIKey
	for _, k := range s.keys {
		if k.Tenant == tenant {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) || out[i].ID < out[j].ID })
	return out, nil
}

// ListChangedSince implements store.APIKeys.
func (s *APIKeys) ListChangedSince(_ context.Context, t time.Time) ([]store.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, ErrDown
	}
	var out []store.APIKey
	for _, k := range s.keys {
		if k.UpdatedAt.After(t) {
			out = append(out, k)
		}
	}
	return out, nil
}

// Revoke implements store.APIKeys.
func (s *APIKeys) Revoke(_ context.Context, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return ErrDown
	}
	k, ok := s.keys[id]
	if !ok {
		return store.ErrNotFound
	}
	if k.RevokedAt == nil {
		k.RevokedAt = &at
	}
	k.UpdatedAt = s.now()
	s.keys[id] = k
	s.notify(id)
	return nil
}

// Listen implements store.APIKeys.
func (s *APIKeys) Listen(ctx context.Context, fn func(id string)) error {
	s.mu.Lock()
	if s.down {
		s.mu.Unlock()
		return ErrDown
	}
	id := s.next
	s.next++
	s.listeners[id] = fn
	s.mu.Unlock()
	<-ctx.Done()
	s.mu.Lock()
	delete(s.listeners, id)
	s.mu.Unlock()
	return ctx.Err()
}

// UsageEvents is an in-memory store.UsageEvents.
type UsageEvents struct {
	mu     sync.Mutex
	events map[string]usage.TokenUsage
	order  []string
	down   bool
}

// NewUsageEvents returns an empty fake.
func NewUsageEvents() *UsageEvents { return &UsageEvents{events: map[string]usage.TokenUsage{}} }

// SetDown simulates database unavailability.
func (s *UsageEvents) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

// InsertBatch implements store.UsageEvents.
func (s *UsageEvents) InsertBatch(_ context.Context, events []usage.TokenUsage) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return 0, ErrDown
	}
	n := 0
	for _, e := range events {
		if _, ok := s.events[e.RequestID]; ok {
			continue
		}
		s.events[e.RequestID] = e
		s.order = append(s.order, e.RequestID)
		n++
	}
	return n, nil
}

// ListAfter implements store.UsageEvents (order of insertion).
func (s *UsageEvents) ListAfter(_ context.Context, _ store.Watermark, limit int) ([]usage.TokenUsage, store.Watermark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []usage.TokenUsage
	for _, id := range s.order {
		out = append(out, s.events[id])
		if len(out) == limit {
			break
		}
	}
	return out, store.Watermark{}, nil
}

// All returns every stored event in insertion order.
func (s *UsageEvents) All() []usage.TokenUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]usage.TokenUsage, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.events[id])
	}
	return out
}

// Batches is an in-memory store.Files and store.Batches.
type Batches struct {
	mu      sync.Mutex
	files   map[string]store.File
	batches map[string]store.Batch
	results map[string]map[int]store.BatchResult
}

// NewBatches returns an empty fake.
func NewBatches() *Batches {
	return &Batches{files: map[string]store.File{}, batches: map[string]store.Batch{}, results: map[string]map[int]store.BatchResult{}}
}

// CreateFile implements store.Files.
func (s *Batches) CreateFile(_ context.Context, f store.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[f.ID]; ok {
		return store.ErrConflict
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now().UTC()
	}
	f.Content = slices.Clone(f.Content)
	s.files[f.ID] = f
	return nil
}

// GetFile implements store.Files.
func (s *Batches) GetFile(_ context.Context, tenant, id string) (store.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[id]
	if !ok || f.Tenant != tenant {
		return store.File{}, store.ErrNotFound
	}
	return f, nil
}

// ListFiles implements store.Files.
func (s *Batches) ListFiles(_ context.Context, tenant, purpose string, limit int) ([]store.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.File
	for _, f := range s.files {
		if f.Tenant == tenant && (purpose == "" || f.Purpose == purpose) {
			f.Content = nil
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DeleteFile implements store.Files.
func (s *Batches) DeleteFile(_ context.Context, tenant, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[id]
	if !ok || f.Tenant != tenant {
		return store.ErrNotFound
	}
	delete(s.files, id)
	return nil
}

// CreateBatch implements store.Batches.
func (s *Batches) CreateBatch(_ context.Context, b store.Batch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.batches[b.ID]; ok {
		return store.ErrConflict
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	s.batches[b.ID] = b
	s.results[b.ID] = map[int]store.BatchResult{}
	return nil
}

// GetBatch implements store.Batches.
func (s *Batches) GetBatch(_ context.Context, tenant, id string) (store.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.batches[id]
	if !ok || (tenant != "" && b.Tenant != tenant) {
		return store.Batch{}, store.ErrNotFound
	}
	return b, nil
}

// ListBatches implements store.Batches.
func (s *Batches) ListBatches(_ context.Context, tenant, after string, limit int) ([]store.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Batch
	for _, b := range s.batches {
		if b.Tenant == tenant {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if after != "" {
		i := slices.IndexFunc(out, func(b store.Batch) bool { return b.ID == after })
		if i >= 0 {
			out = out[i+1:]
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListOpen implements store.Batches.
func (s *Batches) ListOpen(_ context.Context) ([]store.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Batch
	for _, b := range s.batches {
		switch b.Status {
		case store.BatchInProgress, store.BatchFinalizing, store.BatchCancelling:
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// SetStatus implements store.Batches.
func (s *Batches) SetStatus(_ context.Context, id string, status store.BatchStatus, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.batches[id]
	if !ok {
		return store.ErrNotFound
	}
	if b.Status.Terminal() {
		return store.ErrConflict
	}
	b.Status = status
	t := at
	switch status {
	case store.BatchInProgress:
		b.InProgressAt = &t
	case store.BatchFinalizing:
		b.FinalizingAt = &t
	case store.BatchCompleted:
		b.CompletedAt = &t
	case store.BatchFailed:
		b.FailedAt = &t
	case store.BatchCancelling:
		b.CancellingAt = &t
	case store.BatchCancelled:
		b.CancelledAt = &t
	}
	s.batches[id] = b
	return nil
}

// RecordResult implements store.Batches.
func (s *Batches) RecordResult(_ context.Context, r store.BatchResult) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.batches[r.BatchID]
	if !ok {
		return false, store.ErrNotFound
	}
	if _, dup := s.results[r.BatchID][r.Line]; dup {
		return false, nil
	}
	s.results[r.BatchID][r.Line] = r
	if r.StatusCode >= 200 && r.StatusCode < 300 && len(r.Error) == 0 {
		b.Completed++
	} else {
		b.Failed++
	}
	s.batches[r.BatchID] = b
	return true, nil
}

// Results implements store.Batches.
func (s *Batches) Results(_ context.Context, batchID string) ([]store.BatchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BatchResult
	for _, r := range s.results[batchID] {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out, nil
}

// Finish implements store.Batches.
func (s *Batches) Finish(_ context.Context, id string, status store.BatchStatus, outputFileID, errorFileID string, at time.Time) error {
	s.mu.Lock()
	b, ok := s.batches[id]
	if !ok {
		s.mu.Unlock()
		return store.ErrNotFound
	}
	if b.Status.Terminal() {
		s.mu.Unlock()
		return store.ErrConflict
	}
	b.OutputFileID, b.ErrorFileID = outputFileID, errorFileID
	s.batches[id] = b
	s.mu.Unlock()
	return s.SetStatus(context.Background(), id, status, at)
}
