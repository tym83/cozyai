package sandboxapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/store"
)

func TestPostgresKeyAuth(t *testing.T) {
	dsn := os.Getenv("COZYAI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("COZYAI_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := store.Migrate(ctx, db, 0); err != nil {
		t.Fatal(err)
	}
	key := []byte(strings.Repeat("x", 32))
	token := "sk-cozy-test-" + random(32)
	sum := hmac.New(sha256.New, key)
	sum.Write([]byte(token))
	id := random(16)
	_, err = db.Exec(ctx, `INSERT INTO api_keys(id,prefix,hmac,hmac_key_id,owner_kind,owner,tenant,allowed_cidrs) VALUES($1,$2,$3,'test','service','sandbox-test','tenant-a',ARRAY['192.0.2.0/24']::cidr[])`, id, random(8), sum.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = db.Exec(ctx, `DELETE FROM api_keys WHERE id=$1`, id) }()
	auth := &KeyAuth{DB: db, HMACKeys: map[string][]byte{"old": []byte(strings.Repeat("y", 32)), "test": key}}
	tenant, err := auth.Tenant(ctx, token, "192.0.2.5:1234")
	if err != nil || tenant != "tenant-a" {
		t.Fatalf("%s %v", tenant, err)
	}
	for _, tc := range []struct{ token, remote string }{{token, "198.51.100.1:1234"}, {"sk-cozy-wrong", "192.0.2.5:1234"}, {token, "not-an-ip"}} {
		if _, err := auth.Tenant(ctx, tc.token, tc.remote); err == nil {
			t.Fatal("invalid credentials/CIDR accepted")
		}
	}
	if _, err := db.Exec(ctx, `UPDATE api_keys SET revoked_at=now() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Tenant(ctx, token, "192.0.2.5:1234"); err == nil {
		t.Fatal("revoked key cached")
	}
	if _, err := db.Exec(ctx, `UPDATE api_keys SET revoked_at=NULL,expires_at=now()-interval '1 second' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Tenant(ctx, token, "192.0.2.5:1234"); err == nil {
		t.Fatal("expired key accepted")
	}
}
