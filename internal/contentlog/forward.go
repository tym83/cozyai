package contentlog

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type Forwarder struct {
	Store          *Store
	URL, TokenFile string
	Client         *http.Client
}

// Forward locks a bounded batch. Multiple replicas safely deliver disjoint
// batches; a lost HTTP acknowledgement retries the same immutable IDs.
func (f Forwarder) Forward(ctx context.Context) error {
	tx, err := f.Store.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, "SELECT id::text,event FROM guardrail_audit_outbox WHERE delivered_at IS NULL ORDER BY created_at LIMIT 100 FOR UPDATE SKIP LOCKED")
	if err != nil {
		return err
	}
	type record struct {
		ID   string
		Body []byte
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (record, error) { var r record; e := row.Scan(&r.ID, &r.Body); return r, e })
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return tx.Commit(ctx)
	}
	var body bytes.Buffer
	body.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			body.WriteByte(',')
		}
		body.Write(item.Body)
	}
	body.WriteByte(']')
	token, err := os.ReadFile(f.TokenFile)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", f.URL, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := f.Client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("audit collector rejected batch")
	}
	for _, item := range items {
		if _, err = tx.Exec(ctx, "UPDATE guardrail_audit_outbox SET delivered_at=now() WHERE id=$1", item.ID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (f Forwarder) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			call, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = f.Forward(call)
			cancel()
			// Content retention is independent of the WORM audit retention.
			_, _ = f.Store.Pool.Exec(ctx, "DELETE FROM content_logs WHERE id IN (SELECT id FROM content_logs WHERE expires_at<now() LIMIT 1000)")
		}
	}
}
