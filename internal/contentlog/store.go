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

const modeOff = "off"

// Crypto provides per-system encryption and irreversible live-key deletion.
type Crypto interface {
	Create(context.Context, string) error
	Encrypt(context.Context, string, []byte) (string, error)
	Hash(context.Context, string, []byte) (string, error)
	Decrypt(context.Context, string, string) ([]byte, error)
	Destroy(context.Context, string) error
}

// Store persists encrypted content, deletion fences and metadata audit events.
type Store struct {
	Pool   *pgxpool.Pool
	Crypto Crypto
}

// System binds a stable system UID to its content retention policy.
type System struct {
	UID, Tenant, Name, Mode string
	Retention               time.Duration
}

// Event contains audit metadata without request or response content.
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
		return operationError("content AppendAudit", err)
	}
	_, err = tx.Exec(ctx, "INSERT INTO guardrail_audit_outbox(id,event) VALUES ($1,$2)", e.ID, b)
	return operationError("content AppendAudit", err)
}

// Audit commits a metadata event before acknowledging the operation.
func (s *Store) Audit(ctx context.Context, action, actor, tenant, resource string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return operationError("content Audit", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = AppendAudit(ctx, tx, action, actor, tenant, resource); err != nil {
		return operationError("content Audit", err)
	}
	return operationError("commit content transaction", tx.Commit(ctx))
}

func keyName(uid string) string {
	h := sha256.Sum256([]byte(uid))
	return "cozyai-" + hex.EncodeToString(h[:])
}

func (s *Store) Write(ctx context.Context, sys System, phase, action string, body []byte) error {
	if sys.UID == "" || sys.Tenant == "" || sys.Name == "" {
		return errors.New("invalid system identity")
	}
	if sys.Mode != modeOff && sys.Mode != "hashed" && sys.Mode != "encrypted-full" {
		return errors.New("invalid logging mode")
	}
	if sys.Mode != modeOff && (sys.Retention < 24*time.Hour || sys.Retention > 10*366*24*time.Hour) {
		return errors.New("invalid content retention")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return operationError("content Write", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize key creation, encryption, reads and deletion across replicas.
	_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", sys.UID)
	if err != nil {
		return operationError("content Write", err)
	}
	key := keyName(sys.UID)
	_, err = tx.Exec(ctx, "INSERT INTO content_log_keys(system_uid,tenant,system_name,key_name) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING", sys.UID, sys.Tenant, sys.Name, key)
	if err != nil {
		return operationError("content Write", err)
	}
	var destroyed bool
	if err = tx.QueryRow(ctx, "SELECT destroyed FROM content_log_keys WHERE system_uid=$1", sys.UID).Scan(&destroyed); err != nil {
		return operationError("content Write", err)
	}
	if destroyed {
		return errors.New("system key destroyed")
	}
	if err = s.persistContent(ctx, tx, sys, phase, body); err != nil {
		return err
	}
	if err = AppendAudit(ctx, tx, action, "gateway", sys.Tenant, sys.Name); err != nil {
		return operationError("content Write", err)
	}
	return operationError("commit content transaction", tx.Commit(ctx))
}

// Destroy fences future writes before deleting the live transit key.
func (s *Store) Destroy(ctx context.Context, uid string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return operationError("content Destroy", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", uid); err != nil {
		return operationError("content Destroy", err)
	}
	var key, tenant, name string
	var destroyed bool
	err = tx.QueryRow(ctx, "SELECT key_name,tenant,system_name,destroyed FROM content_log_keys WHERE system_uid=$1", uid).Scan(&key, &tenant, &name, &destroyed)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, "INSERT INTO content_log_keys(system_uid,tenant,system_name,key_name,destroyed) VALUES ($1,'','',$2,true)", uid, keyName(uid))
		if err != nil {
			return operationError("content Destroy", err)
		}
		return operationError("commit content transaction", tx.Commit(ctx))
	}
	if err != nil {
		return operationError("content Destroy", err)
	}
	if _, err = tx.Exec(ctx, "UPDATE content_log_keys SET destroyed=true WHERE system_uid=$1", uid); err != nil {
		return operationError("content Destroy", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return operationError("content Destroy", err)
	}
	// Persist the tombstone BEFORE deleting remotely. A crash can only leave a
	// disabled key awaiting retry, never allow recreation after key destruction.
	if err = s.Crypto.Destroy(ctx, key); err != nil {
		return operationError("content Destroy", err)
	}
	// A deletion that won the race before first use has only a UID tombstone;
	// it never created a key/content record and has no tenant audit identity.
	if tenant == "" && name == "" {
		return nil
	}
	return s.Audit(ctx, "content.crypto-shred", "controller", tenant, name)
}

func (s *Store) persistContent(ctx context.Context, tx pgx.Tx, sys System, phase string, body []byte) error {
	if sys.Mode == modeOff {
		return nil
	}
	key := keyName(sys.UID)
	var err error
	if err = s.Crypto.Create(ctx, key); err != nil {
		return operationError("content Write", err)
	}
	var payload string
	if sys.Mode == "hashed" {
		payload, err = s.Crypto.Hash(ctx, key, body)
	} else {
		payload, err = s.Crypto.Encrypt(ctx, key, body)
	}
	if err != nil {
		return operationError("content Write", err)
	}
	_, err = tx.Exec(ctx, "INSERT INTO content_logs(id,system_uid,phase,mode,payload,expires_at) VALUES ($1,$2,$3,$4,$5,$6)", uuid.NewString(), sys.UID, phase, sys.Mode, payload, time.Now().Add(sys.Retention))
	if err != nil {
		return operationError("content Write", err)
	}

	return nil
}
