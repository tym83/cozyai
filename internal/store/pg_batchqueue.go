package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BatchQueue is the producer subset of Jobs used to hand batches to serverless.
// Jobs implementations satisfy it without depending on the gateway package.
type BatchQueue interface {
	EnsureEndpoint(context.Context, string) error
	Enqueue(context.Context, Job, int) error
	Get(context.Context, string, string) (Job, error)
	Cancel(context.Context, string, string) error
}

// PGBatchQueue only produces jobs and observes their results. Worker leasing,
// execution, expiry and retries remain the serverless component's responsibility.
type PGBatchQueue struct{ Pool *pgxpool.Pool }

func (q *PGBatchQueue) EnsureEndpoint(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, q.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "partition/"+id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "SELECT cozyai_ensure_job_partition($1)", id)
		return err
	})
}
func (q *PGBatchQueue) Enqueue(ctx context.Context, j Job, limit int) error {
	return pgx.BeginFunc(ctx, q.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "queue/"+j.Tenant); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM serverless_jobs WHERE endpoint_id=$1 AND id=$2)", j.EndpointID, j.ID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrConflict
		}
		if limit > 0 {
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM serverless_jobs WHERE tenant=$1 AND state IN ('IN_QUEUE','IN_PROGRESS')", j.Tenant).Scan(&n); err != nil {
				return err
			}
			if n >= limit {
				return ErrQueueFull
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO serverless_jobs(endpoint_id,id,tenant,input,input_ref,max_attempts,execution_timeout,ttl,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7::interval,$8::interval,$9)`, j.EndpointID, j.ID, j.Tenant, nullJSON(j.Input), gatewayNullableString(j.InputRef), max(1, j.MaxAttempts), strconv.FormatInt(j.ExecutionTimeout.Microseconds(), 10)+" microseconds", strconv.FormatInt(j.TTL.Microseconds(), 10)+" microseconds", j.ExpiresAt)
		return err
	})
}
func (q *PGBatchQueue) Get(ctx context.Context, ep, id string) (Job, error) {
	j := Job{EndpointID: ep, ID: id}
	var output json.RawMessage
	err := q.Pool.QueryRow(ctx, `SELECT tenant,state,output,coalesce(output_ref,''),coalesce(error,''),created_at,completed_at FROM serverless_jobs WHERE endpoint_id=$1 AND id=$2`, ep, id).Scan(&j.Tenant, &j.State, &output, &j.OutputRef, &j.Error, &j.CreatedAt, &j.CompletedAt)
	j.Output = output
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return j, err
}
func (q *PGBatchQueue) Cancel(ctx context.Context, ep, id string) error {
	_, err := q.Pool.Exec(ctx, `UPDATE serverless_jobs SET cancel_requested=true,state=CASE WHEN state='IN_QUEUE' THEN 'CANCELLED' ELSE state END,completed_at=CASE WHEN state='IN_QUEUE' THEN $3 ELSE completed_at END WHERE endpoint_id=$1 AND id=$2 AND state IN ('IN_QUEUE','IN_PROGRESS')`, ep, id, time.Now().UTC())
	return err
}
