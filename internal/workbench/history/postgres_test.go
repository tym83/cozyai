package history

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/store/pgtest"
)

// This fixture uses actual authenticated encryption, not production OpenBao.
// Transit transport/key lifecycle are qualified separately by contentlog tests.
type testCrypto struct {
	keys       map[string][]byte
	destroyed  map[string]bool
	destroyErr error
}

func (c *testCrypto) Create(_ context.Context, k string) error {
	if c.destroyed[k] {
		return errors.New("destroyed")
	}
	if c.keys[k] == nil {
		c.keys[k] = make([]byte, 32)
		_, err := rand.Read(c.keys[k])
		return err
	}
	return nil
}

func (c *testCrypto) aead(k string) (cipher.AEAD, error) {
	b, err := aes.NewCipher(c.keys[k])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func (c *testCrypto) Encrypt(_ context.Context, k string, b []byte) (string, error) {
	a, err := c.aead(k)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(a.Seal(nonce, nonce, b, nil)), nil
}

func (c *testCrypto) Decrypt(_ context.Context, k, v string) ([]byte, error) {
	a, err := c.aead(k)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(b) < a.NonceSize() {
		return nil, errors.New("bad ciphertext")
	}
	return a.Open(nil, b[:a.NonceSize()], b[a.NonceSize():], nil)
}

func (c *testCrypto) Hash(_ context.Context, k string, b []byte) (string, error) {
	h := hmac.New(sha256.New, c.keys[k])
	_, _ = h.Write(b)
	return "hmac:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (c *testCrypto) Destroy(_ context.Context, k string) error {
	if c.destroyErr != nil {
		return c.destroyErr
	}
	clear(c.keys[k])
	delete(c.keys, k)
	c.destroyed[k] = true
	return nil
}

func TestPostgresHistoryModesBindingRetentionAndDeletion(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := t.Context()
	j, _, p, e := fixture()
	backend := &contentlog.Store{Pool: pool, Crypto: &testCrypto{keys: map[string][]byte{}, destroyed: map[string]bool{}}}
	j.Store = backend
	sys, _ := j.Policy(ctx)
	j.Policy = func(context.Context) (contentlog.System, error) { return sys, nil }
	for _, mode := range []string{"off", "hashed", "encrypted-full"} {
		sys.Mode = mode
		r, err := j.Save(ctx, p, e)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if err = pool.QueryRow(ctx, "SELECT count(*) FROM content_logs WHERE mode=$1", mode).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if mode == "off" {
			if count != 0 || r.ID != "" {
				t.Fatal("off retained history")
			}
			continue
		}
		if count != 1 {
			t.Fatal("missing record")
		}
		var payload string
		if err = pool.QueryRow(ctx, "SELECT payload FROM content_logs WHERE id=$1", r.ID).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(payload, e.Question) || strings.Contains(payload, e.Answer) {
			t.Fatal("plaintext stored")
		}
		if mode == "hashed" {
			if !strings.HasPrefix(payload, "hmac:") {
				t.Fatal("hash missing")
			}
			denied(t, j, p, r.ID, ErrDenied)
			continue
		}
		got, err := j.Read(ctx, p, r.ID, "approval")
		if err != nil || !reflect.DeepEqual(got, e) {
			t.Fatal("encrypted roundtrip", err)
		}
		// Immutable record identity: retrying an ID must not replace its ciphertext.
		if err = backend.WriteRecord(ctx, sys, contentlog.Record{ID: r.ID, Phase: "workbench.history", Action: "history.saved", Actor: p.Subject, Source: "cozyai.workbench", Body: []byte("replacement")}); err == nil {
			t.Fatal("record overwritten")
		}
		got, err = j.Read(ctx, p, r.ID, "approval")
		if err != nil || got.Answer != e.Answer {
			t.Fatal("failed write changed record")
		}
		second := e
		second.Answer = "other private answer"
		other := save(t, j, p, second)
		if _, err = pool.Exec(ctx, "UPDATE content_logs SET payload=(SELECT payload FROM content_logs WHERE id=$1) WHERE id=$2", other.ID, r.ID); err != nil {
			t.Fatal(err)
		}
		denied(t, j, p, r.ID, ErrDenied)
		if _, err = pool.Exec(ctx, "UPDATE content_logs SET payload=$1 WHERE id=$2", payload, r.ID); err != nil {
			t.Fatal(err)
		}
		alien := sys
		alien.Tenant = "tenant-other"
		if err = backend.WriteRecord(ctx, alien, contentlog.Record{ID: uuid.NewString(), Phase: "workbench.history", Action: "history.saved", Actor: "bob", Source: "cozyai.workbench", Body: []byte("other")}); err == nil {
			t.Fatal("system UID rebound across tenants")
		}
		alien = sys
		alien.Name = "other"
		if err = backend.WriteRecord(ctx, alien, contentlog.Record{ID: uuid.NewString(), Phase: "workbench.history", Action: "history.saved", Actor: p.Subject, Source: "cozyai.workbench", Body: []byte("other")}); err == nil {
			t.Fatal("system UID rebound across names")
		}
		if _, err = pool.Exec(ctx, "UPDATE content_logs SET expires_at=now()-interval '1 second' WHERE id=$1", r.ID); err != nil {
			t.Fatal(err)
		}
		denied(t, j, p, r.ID, ErrUnavailable)
		if err = backend.Destroy(ctx, sys.UID); err != nil {
			t.Fatal(err)
		}
		denied(t, j, p, other.ID, ErrUnavailable)
		if r, err = j.Save(ctx, p, e); err == nil || r.ID != "" {
			t.Fatal("destroyed key reused")
		}
	}
	rows, err := pool.Query(ctx, "SELECT event FROM guardrail_audit_outbox")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	saved, read := 0, 0
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		var event contentlog.Event
		if err = json.Unmarshal(b, &event); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), e.Question) || strings.Contains(string(b), e.Answer) {
			t.Fatal("content in audit")
		}
		if event.Source == "cozyai.workbench" {
			if event.Actor != p.Subject || event.Organization != p.Tenant {
				t.Fatal("audit identity changed")
			}
			switch event.Action {
			case "history.saved":
				saved++
			case "history.read":
				read++
			}
		}
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if saved != 4 || read != 2 {
		t.Fatal("missing or nontransactional audit", saved, read)
	}
}

func TestPostgresHistoryAuditFailureRollsBackContent(t *testing.T) {
	pool := pgtest.Pool(t)
	ctx := t.Context()
	j, _, p, e := fixture()
	crypto := &testCrypto{keys: map[string][]byte{}, destroyed: map[string]bool{}}
	backend := &contentlog.Store{Pool: pool, Crypto: crypto}
	j.Store = backend
	if _, err := pool.Exec(ctx, "ALTER TABLE guardrail_audit_outbox ADD CONSTRAINT reject_fixture CHECK (false) NOT VALID"); err != nil {
		t.Fatal(err)
	}
	if r, err := j.Save(ctx, p, e); err == nil || r.ID != "" {
		t.Fatal("acknowledged without audit")
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM content_logs").Scan(&count); err != nil || count != 0 {
		t.Fatal("content persisted without audit", count, err)
	}
	if len(crypto.keys) != 1 {
		t.Fatal("fixture did not create a key before rollback")
	}
	crypto.destroyErr = errors.New("transit unavailable")
	if backend.Destroy(ctx, "system-uid") == nil {
		t.Fatal("missing-key-row cleanup failure ignored")
	}
	var destroyed bool
	if err := pool.QueryRow(ctx, "SELECT destroyed FROM content_log_keys WHERE system_uid='system-uid'").Scan(&destroyed); err != nil || !destroyed {
		t.Fatal("deletion was not fenced before remote failure", err)
	}
	crypto.destroyErr = nil
	if err := backend.Destroy(ctx, "system-uid"); err != nil || len(crypto.keys) != 0 {
		t.Fatal("orphan key not deleted on retry", err)
	}
	if r, err := j.Save(ctx, p, e); err == nil || r.ID != "" {
		t.Fatal("failed write key recreated after deletion")
	}
}

func TestPostgresHistoryGrantRevocationAfterDecrypt(t *testing.T) {
	pool := pgtest.Pool(t)
	j, _, p, e := fixture()
	j.Store = &contentlog.Store{Pool: pool, Crypto: &testCrypto{keys: map[string][]byte{}, destroyed: map[string]bool{}}}
	r := save(t, j, p, e)
	calls := 0
	j.Grants = grantFunc(func(_ context.Context, a, b, r string) (contentlog.Grant, error) {
		calls++
		g := contentlog.Grant{Actor: a, Tenant: b, RequestID: r, SystemUID: "system-uid", Expires: time.Now().Add(time.Hour)}
		if calls > 2 {
			return g, ErrDenied
		}
		return g, nil
	})
	denied(t, j, p, r.ID, ErrDenied)
	if calls != 3 {
		t.Fatal("missing final grant recheck", calls)
	}
}

type auditHook struct {
	Backend
	after func()
}

func (h auditHook) AuditSource(ctx context.Context, s, a, u, t, r string) error {
	if err := h.Backend.AuditSource(ctx, s, a, u, t, r); err != nil {
		return err
	}
	h.after()
	return nil
}

func TestPostgresHistoryRetentionAndTombstoneAfterAudit(t *testing.T) {
	for _, change := range []string{"expiry", "tombstone"} {
		t.Run(change, func(t *testing.T) {
			pool := pgtest.Pool(t)
			ctx := t.Context()
			j, _, p, e := fixture()
			backend := &contentlog.Store{Pool: pool, Crypto: &testCrypto{keys: map[string][]byte{}, destroyed: map[string]bool{}}}
			j.Store = backend
			r := save(t, j, p, e)
			j.Store = auditHook{Backend: backend, after: func() {
				var err error
				if change == "expiry" {
					_, err = pool.Exec(ctx, "UPDATE content_logs SET expires_at=now()-interval '1 second' WHERE id=$1", r.ID)
				} else {
					err = backend.Destroy(ctx, "system-uid")
				}
				if err != nil {
					t.Fatal(err)
				}
			}}
			denied(t, j, p, r.ID, ErrUnavailable)
		})
	}
}
