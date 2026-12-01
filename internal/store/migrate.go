// Package store owns the platform Postgres schema and the repository
// interfaces the components use. Schema changes follow expand/contract: a
// release only adds (tables, nullable columns, indexes, new CHECK values);
// removing or tightening happens in a later release, once no running
// replica of the previous version uses the old shape. Migrations are
// numbered, embedded, applied in order under an advisory lock, and never
// edited after release (a checksum guards this).
package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// advisoryLockID serialises migration runs across replicas ("cozyai" in hex).
const advisoryLockID int64 = 0x636f7a796169

// NoTransactionDirective as the first line of a migration runs it outside a
// transaction (needed for CREATE INDEX CONCURRENTLY). Such a migration must
// be idempotent, because a crash can leave it half-applied.
const NoTransactionDirective = "-- cozyai:no-transaction"

// Migration is one numbered schema change.
type Migration struct {
	Version       int
	Name          string
	SQL           string
	Checksum      string
	NoTransaction bool
}

var migrationName = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// Migrations returns the embedded migrations in version order.
func Migrations() ([]Migration, error) {
	return loadMigrations(migrationFS, "migrations")
}

func loadMigrations(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, e := range entries {
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration file %q does not match NNNN_name.sql", e.Name())
		}
		b, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		v, _ := strconv.Atoi(m[1])
		sum := sha256.Sum256(b)
		sql := string(b)
		out = append(out, Migration{Version: v, Name: m[2], SQL: sql, Checksum: hex.EncodeToString(sum[:]),
			NoTransaction: strings.HasPrefix(sql, NoTransactionDirective)})
	}
	slices.SortFunc(out, func(a, b Migration) int { return a.Version - b.Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migration versions must be contiguous from 1: found %04d at position %d", m.Version, i+1)
		}
	}
	return out, nil
}

// ErrChecksumMismatch means an applied migration was edited after release.
var ErrChecksumMismatch = errors.New("applied migration differs from the embedded one")

// ErrDatabaseAhead means the database has migrations this binary does not
// know: a newer release ran. Older binaries keep working against an expanded
// schema, so callers may log this and continue.
var ErrDatabaseAhead = errors.New("database schema is newer than this binary")

// Migrate applies pending migrations up to and including target (0 means
// all). It returns the versions applied. Concurrent callers serialise on an
// advisory lock; only one applies, the others find nothing to do.
func Migrate(ctx context.Context, pool *pgxpool.Pool, target int) ([]int, error) {
	migrations, err := Migrations()
	if err != nil {
		return nil, err
	}
	return migrate(ctx, pool, migrations, target)
}

func migrate(ctx context.Context, pool *pgxpool.Pool, migrations []Migration, target int) ([]int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, advisoryLockID); err != nil {
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, advisoryLockID) }()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		name       text NOT NULL,
		checksum   text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	applied := map[int]string{}
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			return nil, err
		}
		applied[v] = sum
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	known := map[int]bool{}
	for _, m := range migrations {
		known[m.Version] = true
		if sum, ok := applied[m.Version]; ok && sum != m.Checksum {
			return nil, fmt.Errorf("%w: %04d_%s", ErrChecksumMismatch, m.Version, m.Name)
		}
	}
	var done []int
	for _, m := range migrations {
		if target > 0 && m.Version > target {
			break
		}
		if _, ok := applied[m.Version]; ok {
			continue
		}
		if err := apply(ctx, conn.Conn(), m); err != nil {
			return done, fmt.Errorf("migration %04d_%s: %w", m.Version, m.Name, err)
		}
		done = append(done, m.Version)
	}
	for v := range applied {
		if !known[v] {
			return done, fmt.Errorf("%w: version %d", ErrDatabaseAhead, v)
		}
	}
	return done, nil
}

func apply(ctx context.Context, conn *pgx.Conn, m Migration) error {
	record := `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`
	if m.NoTransaction {
		if _, err := conn.Exec(ctx, m.SQL); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, record, m.Version, m.Name, m.Checksum)
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, record, m.Version, m.Name, m.Checksum)
		return err
	})
}
