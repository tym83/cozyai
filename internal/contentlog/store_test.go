package contentlog

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/store/pgtest"
)

type fakeCrypto struct {
	destroyed bool
	creates   int
}

func (f *fakeCrypto) Create(context.Context, string) error { f.creates++; return nil }
func (f *fakeCrypto) Encrypt(_ context.Context, _ string, b []byte) (string, error) {
	return "cipher:" + base64.StdEncoding.EncodeToString(b), nil
}

func (f *fakeCrypto) Hash(context.Context, string, []byte) (string, error) { return "hmac:opaque", nil }

func (f *fakeCrypto) Decrypt(_ context.Context, _ string, b string) ([]byte, error) {
	if f.destroyed {
		return nil, errors.New("key gone")
	}
	return base64.StdEncoding.DecodeString(strings.TrimPrefix(b, "cipher:"))
}
func (f *fakeCrypto) Destroy(context.Context, string) error { f.destroyed = true; return nil }

type grantFunc func(context.Context, string, string, string) (Grant, error)

func (f grantFunc) Authorize(c context.Context, a, b, d string) (Grant, error) { return f(c, a, b, d) }

func TestPostgresContentModesAndDeletion(t *testing.T) {
	pool := pgtest.Pool(t)
	crypto := &fakeCrypto{}
	s := Store{Pool: pool, Crypto: crypto}
	ctx := t.Context()
	sys := System{UID: "system-uid", Tenant: "tenant", Name: "system", Mode: "off", Retention: 183 * 24 * time.Hour}
	for _, mode := range []string{"off", "hashed", "encrypted-full"} {
		sys.Mode = mode
		if err := s.Write(ctx, sys, "pre", "allow", []byte(`{"text":"secret"}`)); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM content_logs").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	var id string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM content_logs WHERE mode='encrypted-full'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	a := grantFunc(func(context.Context, string, string, string) (Grant, error) {
		return Grant{RequestID: "approved", Actor: "auditor", Tenant: "tenant", SystemUID: sys.UID, Expires: time.Now().Add(time.Hour)}, nil
	})
	if _, err := s.Read(ctx, a, "intruder", "tenant", id, "approved"); err == nil {
		t.Fatal("wrong actor accepted")
	}
	if _, err := s.Read(ctx, a, "auditor", "other", id, "approved"); err == nil {
		t.Fatal("wrong tenant accepted")
	}
	plain, err := s.Read(ctx, a, "auditor", "tenant", id, "approved")
	if err != nil || string(plain) != `{"text":"secret"}` {
		t.Fatal(string(plain), err)
	}
	if err := s.Destroy(ctx, sys.UID); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, sys, "pre", "allow", nil); err == nil {
		t.Fatal("destroyed key recreated")
	}
	if _, err := s.Read(ctx, a, "auditor", "tenant", id, "approved"); err == nil {
		t.Fatal("destroyed key readable")
	}
	if err := s.Destroy(ctx, "never-used"); err != nil {
		t.Fatal(err)
	}
	if err := s.Destroy(ctx, "never-used"); err != nil {
		t.Fatal("retry of unused system deletion", err)
	}
	sys.UID = "never-used"
	if err := s.Write(ctx, sys, "pre", "allow", nil); err == nil {
		t.Fatal("deletion/enrollment race")
	}
}
