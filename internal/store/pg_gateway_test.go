package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/usage"
)

func migrated(t *testing.T) *PGAPIKeys {
	t.Helper()
	pool := testPool(t)
	if _, err := Migrate(t.Context(), pool, 0); err != nil {
		t.Fatal(err)
	}
	return NewPGAPIKeys(pool)
}

func TestAPIKeysPostgres(t *testing.T) {
	keys := migrated(t)
	ctx := t.Context()
	rpm := int32(60)
	budget := Decimal("12.500000000")
	k := APIKey{ID: "6f1c1a52-6f5e-4b8a-9a43-1d6f2f1d0a01", AgentPolicy: "analyst", Prefix: "abcd1234", HMAC: []byte{1, 2, 3}, HMACKeyID: "v1",
		Name: "ci", OwnerKind: "service", Owner: "ci", Tenant: "tenant-a", AllowedModels: []string{"llama"}, RPMLimit: &rpm,
		Budget: &budget, BudgetPeriod: "month", AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	if err := keys.Create(ctx, k); err != nil {
		t.Fatal(err)
	}
	if err := keys.Create(ctx, k); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate create: %v", err)
	}
	got, err := keys.GetByHMAC(ctx, []byte{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if got.AgentPolicy != k.AgentPolicy || got.ID != k.ID || *got.RPMLimit != 60 || string(*got.Budget) != "12.500000000" || got.AllowedCIDRs[0].String() != "10.0.0.0/8" ||
		!slices.Equal(got.AllowedModels, []string{"llama"}) || got.Source != KeySourceAPI {
		t.Fatalf("round trip: %+v", got)
	}
	if _, err := keys.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}

	notified := make(chan string, 4)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_ = keys.Listen(lctx, func(id string) {
			// PostgreSQL notification channels are shared across test schemas.
			if id == k.ID {
				select {
				case notified <- id:
				case <-lctx.Done():
				}
			}
		})
	}()
	time.Sleep(200 * time.Millisecond)

	// Exercise foreign notifications even when no other package runs in parallel.
	mustExec(t, keys.pool, "SELECT pg_notify($1, $2)", NotifyChannelAPIKeys, "00000000-0000-0000-0000-000000000002")
	before := time.Now().Add(-time.Second)
	if err := keys.Revoke(ctx, k.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-notified:
		if id != k.ID {
			t.Fatalf("notified %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	changed, err := keys.ListChangedSince(ctx, before)
	if err != nil || len(changed) != 1 || changed[0].RevokedAt == nil {
		t.Fatalf("changed: %v %+v", err, changed)
	}

	g := APIKey{ID: "6f1c1a52-6f5e-4b8a-9a43-1d6f2f1d0a02", Prefix: "gitops01", HMAC: []byte{9}, HMACKeyID: "v1", OwnerKind: "service",
		Owner: "svc", Tenant: "tenant-a", K8sRef: "tenant-a/key/uid1"}
	if err := keys.UpsertGitOps(ctx, g); err != nil {
		t.Fatal(err)
	}
	g.HMAC = nil
	g.Name = "renamed"
	if err := keys.UpsertGitOps(ctx, g); err != nil {
		t.Fatal(err)
	}
	got, err = keys.Get(ctx, g.ID)
	if err != nil || got.Name != "renamed" || !slices.Equal(got.HMAC, []byte{9}) || got.Source != KeySourceGitOps {
		t.Fatalf("gitops upsert: %v %+v", err, got)
	}
	list, err := keys.ListByTenant(ctx, "tenant-a")
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %d", err, len(list))
	}
}

func TestUsageEventsPostgres(t *testing.T) {
	keys := migrated(t)
	ev := NewPGUsageEvents(keys.pool)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	e := usage.TokenUsage{RequestID: "r1", Attribution: usage.Attribution{Tenant: "t", KeyID: "k1", Model: "m"}, Endpoint: "t/e",
		Route: "chat.completions", InputTokens: 10, OutputTokens: 5, CachedInputTokens: 2, StatusCode: 200, StartedAt: now, FinishedAt: now}
	e2 := e
	e2.RequestID = "r2"
	e2.Batch = true
	n, err := ev.InsertBatch(ctx, []usage.TokenUsage{e, e2})
	if err != nil || n != 2 {
		t.Fatalf("insert: %v %d", err, n)
	}
	n, err = ev.InsertBatch(ctx, []usage.TokenUsage{e, e2})
	if err != nil || n != 0 {
		t.Fatalf("replay must be idempotent: %v %d", err, n)
	}
	got, w, err := ev.ListAfter(ctx, Watermark{}, 10)
	if err != nil || len(got) != 2 || w.ID == "" {
		t.Fatalf("list: %v %d", err, len(got))
	}
	sums, err := ev.SumByKey(ctx, "k1", now.Add(-time.Minute))
	if err != nil || len(sums) != 2 || sums[0].InputTokens != 10 || sums[1].Batch != true {
		t.Fatalf("sums: %v %+v", err, sums)
	}
}

func TestBatchesPostgres(t *testing.T) {
	keys := migrated(t)
	s := NewPGBatches(keys.pool)
	ctx := t.Context()
	if err := s.CreateFile(ctx, File{ID: "file-1", Tenant: "t", Purpose: "batch", Filename: "in.jsonl", Bytes: 3, SHA256: "x", Content: []byte("abc")}); err != nil {
		t.Fatal(err)
	}
	f, err := s.GetFile(ctx, "t", "file-1")
	if err != nil || string(f.Content) != "abc" {
		t.Fatalf("file: %v %+v", err, f)
	}
	if _, err := s.GetFile(ctx, "other", "file-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tenant isolation: %v", err)
	}
	now := time.Now()
	b := Batch{ID: "batch_1", Tenant: "t", Endpoint: "/v1/chat/completions", InputFileID: "file-1", CompletionWindow: "24h",
		QueueID: "batch-x", Status: BatchInProgress, Total: 2, CreatedAt: now, InProgressAt: &now, ExpiresAt: now.Add(24 * time.Hour),
		Attribution: json.RawMessage(`{"tenant":"t"}`)}
	if err := s.CreateBatch(ctx, b); err != nil {
		t.Fatal(err)
	}
	for _, r := range []BatchResult{{BatchID: "batch_1", Line: 0, CustomID: "a", StatusCode: 200, Body: json.RawMessage(`{"ok":1}`), RequestID: "q0"},
		{BatchID: "batch_1", Line: 0, CustomID: "a", StatusCode: 200, RequestID: "q0"},
		{BatchID: "batch_1", Line: 1, CustomID: "b", StatusCode: 500, Error: json.RawMessage(`{"code":"x"}`), RequestID: "q1"}} {
		if _, err := s.RecordResult(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetBatch(ctx, "t", "batch_1")
	if err != nil || got.Completed != 1 || got.Failed != 1 {
		t.Fatalf("counts: %v %+v", err, got)
	}
	open, err := s.ListOpen(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("open: %v %d", err, len(open))
	}
	if err := s.Finish(ctx, "batch_1", BatchCompleted, "file-1", "", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, "batch_1", BatchCancelling, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal status must stick: %v", err)
	}
	res, err := s.Results(ctx, "batch_1")
	if err != nil || len(res) != 2 || res[1].CustomID != "b" {
		t.Fatalf("results: %v %+v", err, res)
	}
	if err := s.DeleteFile(ctx, "t", "file-1"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ListFiles(ctx, "t", "", 10); len(list) != 0 {
		t.Fatalf("deleted file listed")
	}
}

func TestBatchQueuePostgres(t *testing.T) {
	keys := migrated(t)
	q := &PGBatchQueue{Pool: keys.pool}
	ctx := t.Context()
	ep := "gateway-batch-test"
	if err := q.EnsureEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	if err := q.EnsureEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	j := Job{EndpointID: ep, ID: "6f1c1a52-6f5e-4b8a-9a43-1d6f2f1d0a05", Tenant: "tenant-a", Input: []byte(`{"kind":"batch"}`), MaxAttempts: 3, ExecutionTimeout: 24 * time.Hour, TTL: 24 * time.Hour}
	if err := q.Enqueue(ctx, j, 1); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, j, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	another := j
	another.ID = "6f1c1a52-6f5e-4b8a-9a43-1d6f2f1d0a06"
	if err := q.Enqueue(ctx, another, 1); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("queue bound: %v", err)
	}
	got, err := q.Get(ctx, ep, j.ID)
	if err != nil || got.State != JobInQueue {
		t.Fatal(got, err)
	}
	if err = q.Cancel(ctx, ep, j.ID); err != nil {
		t.Fatal(err)
	}
	got, err = q.Get(ctx, ep, j.ID)
	if err != nil || got.State != JobCancelled || got.CompletedAt == nil {
		t.Fatal(got, err)
	}
}
