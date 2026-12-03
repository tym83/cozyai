package contentlog

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Grant is returned only by a trusted ChangeRequest reader, never deserialized
// from the content read request. The request binds actor, system and expiry.
type Grant struct {
	RequestID, Actor, Tenant, SystemUID string
	Expires                             time.Time
}
type Authorizer interface {
	Authorize(context.Context, string, string, string) (Grant, error)
}

func (s *Store) Read(ctx context.Context, a Authorizer, actor, tenant, id, requestID string) ([]byte, error) {
	grant, err := a.Authorize(ctx, actor, tenant, requestID)
	if err != nil {
		return nil, err
	}
	if grant.Actor != actor || grant.Tenant != tenant || grant.RequestID != requestID || !grant.Expires.After(time.Now()) {
		return nil, errors.New("content access denied")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", grant.SystemUID); err != nil {
		return nil, err
	}
	var key, payload string
	err = tx.QueryRow(ctx, `SELECT k.key_name,l.payload FROM content_logs l JOIN content_log_keys k USING(system_uid)
WHERE l.id=$1 AND k.system_uid=$2 AND k.tenant=$3 AND NOT k.destroyed AND l.mode='encrypted-full' AND l.expires_at>now()`, id, grant.SystemUID, tenant).Scan(&key, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("content unavailable")
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.Crypto.Decrypt(ctx, key, payload)
	if err != nil {
		return nil, err
	}
	if err = AppendAudit(ctx, tx, "content-log-access", actor, tenant, requestID+"/"+id); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return plain, nil
}
