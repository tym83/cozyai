package serverless

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
)

func TestKeyValidationPostgres(t *testing.T) {
	dsn := os.Getenv("COZYAI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("COZYAI_TEST_PG_DSN is not set")
	}
	admin, e := pgx.Connect(t.Context(), dsn)
	if e != nil {
		t.Fatal(e)
	}
	schema := fmt.Sprintf("auth_test_%d", time.Now().UnixNano())
	if _, e = admin.Exec(t.Context(), "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	defer func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	}()
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil {
		t.Fatal(e)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, e := pgxpool.NewWithConfig(t.Context(), cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	if _, e = store.Migrate(t.Context(), p, 0); e != nil {
		t.Fatal(e)
	}
	secret := []byte("test-only-012345678901234567890123456789")
	token := "externally-provisioned-test-secret"
	id := uuid.NewString()
	if _, e = p.Exec(t.Context(), `INSERT INTO api_keys(id,prefix,hmac,hmac_key_id,owner_kind,owner,tenant) VALUES($1,'test0001',$2,'v1','service','test','tenant')`, id, Digest(secret, token)); e != nil {
		t.Fatal(e)
	}
	ring, e := keymaterial.NewKeyring("v2", map[string][]byte{"v1": secret, "v2": []byte("another-test-only-012345678901234567890123456789")})
	if e != nil {
		t.Fatal(e)
	}
	a := PGAuthenticator{Pool: p, Ring: ring}
	for _, tc := range []struct {
		name, sql, address string
		allowed            bool
	}{
		{"unrestricted", `SELECT 1`, "127.0.0.1", true},
		{"CIDR allowed", `UPDATE api_keys SET allowed_cidrs=ARRAY['127.0.0.0/8'::cidr]`, "127.0.0.1", true},
		{"CIDR denied", `SELECT 1`, "10.0.0.1", false},
		{"expired", `UPDATE api_keys SET expires_at=now()-interval '1 second'`, "127.0.0.1", false},
		{"revoked", `UPDATE api_keys SET expires_at=NULL,revoked_at=now()`, "127.0.0.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, e := p.Exec(t.Context(), tc.sql); e != nil {
				t.Fatal(e)
			}
			k, e := a.Authenticate(t.Context(), token, netip.MustParseAddr(tc.address))
			if (e == nil) != tc.allowed {
				t.Fatalf("allowed=%v error=%v", tc.allowed, e)
			}
			if e == nil && k.Tenant != "tenant" {
				t.Fatal(k)
			}
		})
	}
}
