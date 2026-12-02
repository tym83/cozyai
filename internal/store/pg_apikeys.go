package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGAPIKeys implements APIKeys on the platform Postgres.
type PGAPIKeys struct {
	pool *pgxpool.Pool
}

// NewPGAPIKeys returns the Postgres key repository.
func NewPGAPIKeys(pool *pgxpool.Pool) *PGAPIKeys { return &PGAPIKeys{pool: pool} }

var _ APIKeys = (*PGAPIKeys)(nil)

const apiKeyColumns = `id::text, prefix, hmac, hmac_key_id, name, owner_kind, owner, tenant, org, tier, project, component,
	aisystem, allowed_models, rpm_limit, tpm_limit, max_concurrency, budget::text, budget_period, allowed_cidrs::text[],
	expires_at, created_at, updated_at, revoked_at, source, coalesce(k8s_ref, ''), agent_policy`

func scanAPIKey(row pgx.Row) (APIKey, error) {
	var k APIKey
	var budget, period *string
	var cidrs []string
	err := row.Scan(&k.ID, &k.Prefix, &k.HMAC, &k.HMACKeyID, &k.Name, &k.OwnerKind, &k.Owner, &k.Tenant, &k.Org, &k.Tier,
		&k.Project, &k.Component, &k.AISystem, &k.AllowedModels, &k.RPMLimit, &k.TPMLimit, &k.MaxConcurrency, &budget, &period,
		&cidrs, &k.ExpiresAt, &k.CreatedAt, &k.UpdatedAt, &k.RevokedAt, &k.Source, &k.K8sRef, &k.AgentPolicy)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, err
	}
	if budget != nil {
		d := Decimal(*budget)
		k.Budget = &d
	}
	if period != nil {
		k.BudgetPeriod = *period
	}
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return APIKey{}, fmt.Errorf("key %s: bad cidr %q: %w", k.ID, c, err)
		}
		k.AllowedCIDRs = append(k.AllowedCIDRs, p)
	}
	if k.AllowedModels == nil {
		k.AllowedModels = []string{}
	}
	return k, nil
}

func keyArgs(k APIKey) []any {
	var budget, period any
	if k.Budget != nil {
		budget = string(*k.Budget)
		period = k.BudgetPeriod
	}
	cidrs := make([]string, 0, len(k.AllowedCIDRs))
	for _, p := range k.AllowedCIDRs {
		cidrs = append(cidrs, p.String())
	}
	models := k.AllowedModels
	if models == nil {
		models = []string{}
	}
	var ref any
	if k.K8sRef != "" {
		ref = k.K8sRef
	}
	source := k.Source
	if source == "" {
		source = KeySourceAPI
	}
	return []any{k.ID, k.Prefix, k.HMAC, k.HMACKeyID, k.Name, k.OwnerKind, k.Owner, k.Tenant, k.Org, k.Tier, k.Project,
		k.Component, k.AISystem, models, k.RPMLimit, k.TPMLimit, k.MaxConcurrency, budget, period, cidrs, k.ExpiresAt,
		source, ref, k.AgentPolicy}
}

// Create inserts a new key. A duplicate prefix or HMAC returns ErrConflict.
func (s *PGAPIKeys) Create(ctx context.Context, k APIKey) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO api_keys (id, prefix, hmac, hmac_key_id, name, owner_kind, owner, tenant, org, tier,
		project, component, aisystem, allowed_models, rpm_limit, tpm_limit, max_concurrency, budget, budget_period, allowed_cidrs,
		expires_at, source, k8s_ref, agent_policy)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18::numeric, $19, $20::cidr[], $21, $22, $23, $24)`,
		keyArgs(k)...)
	return mapUnique(err)
}

// UpsertGitOps creates the projection of an APIKey object or updates its
// attributes. HMAC, prefix and HMAC key id change only when k.HMAC is set
// and differs (external secret rotation, lost target Secret).
func (s *PGAPIKeys) UpsertGitOps(ctx context.Context, k APIKey) error {
	if k.K8sRef == "" {
		return errors.New("gitops key needs k8s_ref")
	}
	k.Source = KeySourceGitOps
	if k.HMAC == nil {
		k.HMAC = []byte{}
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO api_keys (id, prefix, hmac, hmac_key_id, name, owner_kind, owner, tenant, org, tier,
		project, component, aisystem, allowed_models, rpm_limit, tpm_limit, max_concurrency, budget, budget_period, allowed_cidrs,
		expires_at, source, k8s_ref, agent_policy)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18::numeric, $19, $20::cidr[], $21, $22, $23, $24)
		ON CONFLICT (k8s_ref) DO UPDATE SET
			prefix = CASE WHEN length(EXCLUDED.hmac) > 0 THEN EXCLUDED.prefix ELSE api_keys.prefix END,
			hmac = CASE WHEN length(EXCLUDED.hmac) > 0 THEN EXCLUDED.hmac ELSE api_keys.hmac END,
			hmac_key_id = CASE WHEN length(EXCLUDED.hmac) > 0 THEN EXCLUDED.hmac_key_id ELSE api_keys.hmac_key_id END,
			name = EXCLUDED.name, owner_kind = EXCLUDED.owner_kind, owner = EXCLUDED.owner, tenant = EXCLUDED.tenant,
			org = EXCLUDED.org, tier = EXCLUDED.tier, project = EXCLUDED.project, component = EXCLUDED.component,
			agent_policy = EXCLUDED.agent_policy, aisystem = EXCLUDED.aisystem, allowed_models = EXCLUDED.allowed_models, rpm_limit = EXCLUDED.rpm_limit,
			tpm_limit = EXCLUDED.tpm_limit, max_concurrency = EXCLUDED.max_concurrency, budget = EXCLUDED.budget,
			budget_period = EXCLUDED.budget_period, allowed_cidrs = EXCLUDED.allowed_cidrs, expires_at = EXCLUDED.expires_at,
			revoked_at = NULL, updated_at = now()`, keyArgs(k)...)
	return mapUnique(err)
}

// GetByHMAC returns the key with the given HMAC, revoked or not.
func (s *PGAPIKeys) GetByHMAC(ctx context.Context, hmac []byte) (APIKey, error) {
	return scanAPIKey(s.pool.QueryRow(ctx, `SELECT `+apiKeyColumns+` FROM api_keys WHERE hmac = $1`, hmac))
}

// Get returns a key by id.
func (s *PGAPIKeys) Get(ctx context.Context, id string) (APIKey, error) {
	if !isUUID(id) {
		return APIKey{}, ErrNotFound
	}
	return scanAPIKey(s.pool.QueryRow(ctx, `SELECT `+apiKeyColumns+` FROM api_keys WHERE id = $1::uuid`, id))
}

// ListByTenant returns the tenant's keys, revoked ones included, newest first.
func (s *PGAPIKeys) ListByTenant(ctx context.Context, tenant string) ([]APIKey, error) {
	return s.list(ctx, `SELECT `+apiKeyColumns+` FROM api_keys WHERE tenant = $1 ORDER BY created_at DESC, id`, tenant)
}

// ListChangedSince returns keys updated strictly after t, including revoked
// ones, so that a resync also learns revocations.
func (s *PGAPIKeys) ListChangedSince(ctx context.Context, t time.Time) ([]APIKey, error) {
	return s.list(ctx, `SELECT `+apiKeyColumns+` FROM api_keys WHERE updated_at > $1 ORDER BY updated_at, id`, t)
}

func (s *PGAPIKeys) list(ctx context.Context, q string, args ...any) ([]APIKey, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Revoke marks the key revoked at the given time; revoking twice keeps the
// first time. Unknown ids return ErrNotFound.
func (s *PGAPIKeys) Revoke(ctx context.Context, id string, at time.Time) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET revoked_at = coalesce(revoked_at, $2), updated_at = now() WHERE id = $1::uuid`, id, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Listen delivers ids from channel cozyai_api_keys until ctx ends or the
// connection fails; callers reconnect and resync after an error.
func (s *PGAPIKeys) Listen(ctx context.Context, fn func(id string)) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannelAPIKeys); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN "+NotifyChannelAPIKeys)
	}()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The connection is broken; do not return it to the pool.
			_ = conn.Conn().Close(context.Background())
			return err
		}
		fn(n.Payload)
	}
}

func mapUnique(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrConflict, pgErr.ConstraintName)
	}
	return err
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}
