package contentlog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Crypto interface {
	Create(context.Context, string) error
	Encrypt(context.Context, string, []byte) (string, error)
	Hash(context.Context, string, []byte) (string, error)
	Decrypt(context.Context, string, string) ([]byte, error)
	Destroy(context.Context, string) error
}
type Store struct {
	Pool   *pgxpool.Pool
	Crypto Crypto
}
type System struct {
	UID, Tenant, Name, Mode string
	Retention               time.Duration
}
type Event struct {
	Version      string `json:"version"`
	ID           string `json:"id"`
	Time         string `json:"time"`
	Source       string `json:"source"`
	Action       string `json:"action"`
	Actor        string `json:"actor"`
	Organization string `json:"organization"`
	Resource     string `json:"resource"`
}

// AppendAudit persists before returning success. The forwarder sends the same
// immutable event ID on retries; the AEP collector owns WORM/hash-chain export.
func AppendAudit(ctx context.Context, tx pgx.Tx, action, actor, tenant, resource string) error {
	if action == "" || actor == "" || tenant == "" || resource == "" {
		return errors.New("missing audit identity")
	}
	e := Event{Version: "aep.audit/v1", ID: uuid.NewString(), Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.guardrails", Action: action, Actor: actor, Organization: tenant, Resource: resource}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO guardrail_audit_outbox(id,event) VALUES ($1,$2)", e.ID, b)
	return err
}
func (s *Store) Audit(ctx context.Context, action, actor, tenant, resource string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = AppendAudit(ctx, tx, action, actor, tenant, resource); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func keyName(uid string) string {
	h := sha256.Sum256([]byte(uid))
	return "cozyai-" + hex.EncodeToString(h[:])
}

func (s *Store) Write(ctx context.Context, sys System, phase, action string, body []byte) error {
	if sys.UID == "" || sys.Tenant == "" || sys.Name == "" {
		return errors.New("invalid system identity")
	}
	if sys.Mode != "off" && sys.Mode != "hashed" && sys.Mode != "encrypted-full" {
		return errors.New("invalid logging mode")
	}
	if sys.Mode != "off" && (sys.Retention < 24*time.Hour || sys.Retention > 10*366*24*time.Hour) {
		return errors.New("invalid content retention")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize key creation, encryption, reads and deletion across replicas.
	_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", sys.UID)
	if err != nil {
		return err
	}
	key := keyName(sys.UID)
	_, err = tx.Exec(ctx, "INSERT INTO content_log_keys(system_uid,tenant,system_name,key_name) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING", sys.UID, sys.Tenant, sys.Name, key)
	if err != nil {
		return err
	}
	var destroyed bool
	if err = tx.QueryRow(ctx, "SELECT destroyed FROM content_log_keys WHERE system_uid=$1", sys.UID).Scan(&destroyed); err != nil {
		return err
	}
	if destroyed {
		return errors.New("system key destroyed")
	}
	if sys.Mode != "off" {
		if err = s.Crypto.Create(ctx, key); err != nil {
			return err
		}
		var payload string
		if sys.Mode == "hashed" {
			payload, err = s.Crypto.Hash(ctx, key, body)
		} else {
			payload, err = s.Crypto.Encrypt(ctx, key, body)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO content_logs(id,system_uid,phase,mode,payload,expires_at) VALUES ($1,$2,$3,$4,$5,$6)", uuid.NewString(), sys.UID, phase, sys.Mode, payload, time.Now().Add(sys.Retention))
		if err != nil {
			return err
		}
	}
	if err = AppendAudit(ctx, tx, action, "gateway", sys.Tenant, sys.Name); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Destroy(ctx context.Context, uid string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", uid); err != nil {
		return err
	}
	var key, tenant, name string
	var destroyed bool
	err = tx.QueryRow(ctx, "SELECT key_name,tenant,system_name,destroyed FROM content_log_keys WHERE system_uid=$1", uid).Scan(&key, &tenant, &name, &destroyed)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, "INSERT INTO content_log_keys(system_uid,tenant,system_name,key_name,destroyed) VALUES ($1,'','',$2,true)", uid, keyName(uid))
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE content_log_keys SET destroyed=true WHERE system_uid=$1", uid); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	// Persist the tombstone BEFORE deleting remotely. A crash can only leave a
	// disabled key awaiting retry, never allow recreation after key destruction.
	if err = s.Crypto.Destroy(ctx, key); err != nil {
		return err
	}
	// A deletion that won the race before first use has only a UID tombstone;
	// it never created a key/content record and has no tenant audit identity.
	if tenant == "" && name == "" {
		return nil
	}
	return s.Audit(ctx, "content.crypto-shred", "controller", tenant, name)
}
