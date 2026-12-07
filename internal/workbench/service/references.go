package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

// authorizeReferenceHTTP discloses no source text and issues no reusable grant.
// History ownership, complete provenance and content-log-access are separate gates.
func (s *Server) authorizeReferenceHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	ctx, cancel := context.WithTimeout(r.Context(), rag.MaxRequestDuration)
	defer cancel()
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		fail(http.StatusUnauthorized, "unauthorized")
		return
	}
	p, err := s.Auth.Authenticate(ctx, token)
	if err != nil || p.Tenant != s.Tenant {
		fail(http.StatusForbidden, "forbidden")
		return
	}
	knowledge, err := s.Knowledge()
	if err != nil || knowledge.Name == "" || knowledge.Suspended {
		fail(http.StatusServiceUnavailable, "knowledge_unavailable")
		return
	}
	refs, err := decodeReferences(w, r)
	if err != nil {
		fail(http.StatusBadRequest, "invalid_request")
		return
	}
	nonces := r.Header.Values(rag.ReferenceNonceHeader)
	if !validReferenceNonce(nonces) {
		fail(http.StatusBadRequest, "invalid_request")
		return
	}
	if problem := s.checkSavedReferences(ctx, p, knowledge, refs, time.Now); problem != nil {
		fail(problem.status, problem.code)
		return
	}
	bindReferenceResponse(w.Header(), p, knowledge.Name, nonces)
	w.WriteHeader(http.StatusNoContent)
}

// ErrSourceAuthorizationUnavailable means no current source decision is available.
var ErrSourceAuthorizationUnavailable = errors.New("source authorization unavailable")

// AuthorizeReferences is the in-process history source adapter. The caller must
// supply a freshly authenticated principal; this method does not authenticate
// client input. It retains no identity/token state and uses the same current
// configuration, all-replica checks and durable audit as the HTTP endpoint.
func (s *Server) AuthorizeReferences(ctx context.Context, p rag.Principal, kb string, refs []rag.Reference, now func() time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, rag.MaxRequestDuration)
	defer cancel()
	if s == nil || s.Knowledge == nil || now == nil || ctx.Err() != nil {
		return ErrSourceAuthorizationUnavailable
	}
	if p.Tenant != s.Tenant {
		return rag.ErrDenied
	}
	if _, err := rag.Filter(p, kb, now()); err != nil {
		return rag.ErrDenied
	}
	knowledge, err := s.Knowledge()
	if err != nil || knowledge.Name == "" || knowledge.Suspended {
		return ErrSourceAuthorizationUnavailable
	}
	if kb != knowledge.Name {
		return rag.ErrDenied
	}
	if problem := s.checkSavedReferences(ctx, p, knowledge, refs, now); problem != nil {
		if problem.status == http.StatusForbidden {
			return rag.ErrDenied
		}
		return ErrSourceAuthorizationUnavailable
	}
	return nil
}

func (s *Server) checkSavedReferences(ctx context.Context, p rag.Principal, knowledge Knowledge, refs []rag.Reference, now func() time.Time) *requestFailure {
	requestID := uuid.NewString()
	record := func(phase, result string) error {
		if s.Audit == nil {
			return errors.New("audit unavailable")
		}
		return s.Audit.Append(audit.Event{ID: requestID + "/" + phase, Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: "knowledge.references." + phase, Actor: p.Subject, Organization: s.Tenant, Resource: knowledge.Name, Details: audit.Details{RequestID: requestID, Policy: knowledge.Name, AISystem: knowledge.AISystem, Result: result}})
	}
	if record("requested", "accepted") != nil {
		return &requestFailure{http.StatusServiceUnavailable, auditUnavailable}
	}
	sourceFailure := func(err error) *requestFailure {
		status, code := http.StatusServiceUnavailable, "source_unavailable"
		if errors.Is(err, rag.ErrDenied) {
			status, code = http.StatusForbidden, "source_access_changed"
		}
		if record("denied", code) != nil {
			status, code = http.StatusServiceUnavailable, auditUnavailable
		}
		return &requestFailure{status, code}
	}
	if err := s.Index.AuthorizeReferences(ctx, p, knowledge.Name, refs, now); err != nil {
		return sourceFailure(err)
	}
	if record("checked", "authorized") != nil {
		return &requestFailure{http.StatusServiceUnavailable, auditUnavailable}
	}
	// Audit persistence may block. Repeat the index check afterwards so its delay
	// cannot turn a current authorization into a stale release decision.
	if err := s.Index.AuthorizeReferences(ctx, p, knowledge.Name, refs, now); err != nil {
		return sourceFailure(err)
	}
	current, err := s.Knowledge()
	if err != nil || current != knowledge || ctx.Err() != nil {
		return &requestFailure{http.StatusServiceUnavailable, "knowledge_changed"}
	}
	return nil
}

func bindReferenceResponse(header http.Header, p rag.Principal, kb string, nonces []string) {
	header.Set(rag.ReferenceKnowledgeHeader, kb)
	header.Set(rag.ReferenceTenantHeader, p.Tenant)
	subjectDigest := sha256.Sum256([]byte(p.Subject))
	header.Set(rag.ReferenceSubjectHeader, hex.EncodeToString(subjectDigest[:]))
	if len(nonces) == 1 {
		header.Set(rag.ReferenceNonceHeader, nonces[0])
	}
}

func validReferenceNonce(values []string) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	parsed, err := uuid.Parse(values[0])
	return err == nil && parsed != uuid.Nil && parsed.String() == values[0]
}

func decodeReferences(w http.ResponseWriter, r *http.Request) ([]rag.Reference, error) {
	var input struct {
		References []rag.Reference `json:"references"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		return nil, errors.New("invalid references")
	}
	var extra any
	if !errors.Is(decoder.Decode(&extra), io.EOF) || len(input.References) == 0 || len(input.References) > 100 {
		return nil, errors.New("invalid references")
	}
	return input.References, nil
}
