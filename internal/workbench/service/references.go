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

// authorizeReferences discloses no source text and issues no reusable grant.
// History ownership, complete provenance and content-log-access are separate gates.
func (s *Server) authorizeReferences(w http.ResponseWriter, r *http.Request) {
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
	requestID := uuid.NewString()
	record := func(phase, result string) error {
		if s.Audit == nil {
			return errors.New("audit unavailable")
		}
		return s.Audit.Append(audit.Event{ID: requestID + "/" + phase, Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: "knowledge.references." + phase, Actor: p.Subject, Organization: s.Tenant, Resource: knowledge.Name, Details: audit.Details{RequestID: requestID, Policy: knowledge.Name, AISystem: knowledge.AISystem, Result: result}})
	}
	if record("requested", "accepted") != nil {
		fail(http.StatusServiceUnavailable, "audit_unavailable")
		return
	}
	sourceFailure := func(err error) {
		status, code := http.StatusServiceUnavailable, "source_unavailable"
		if errors.Is(err, rag.ErrDenied) {
			status, code = http.StatusForbidden, "source_access_changed"
		}
		if record("denied", code) != nil {
			status, code = http.StatusServiceUnavailable, "audit_unavailable"
		}
		fail(status, code)
	}
	if err = s.Index.AuthorizeReferences(ctx, p, knowledge.Name, refs, time.Now); err != nil {
		sourceFailure(err)
		return
	}
	if record("checked", "authorized") != nil {
		fail(http.StatusServiceUnavailable, "audit_unavailable")
		return
	}
	// Audit persistence may block. Repeat the index check afterwards so its delay
	// cannot turn a current authorization into a stale release decision.
	if err = s.Index.AuthorizeReferences(ctx, p, knowledge.Name, refs, time.Now); err != nil {
		sourceFailure(err)
		return
	}
	current, err := s.Knowledge()
	if err != nil || current != knowledge || ctx.Err() != nil {
		fail(http.StatusServiceUnavailable, "knowledge_changed")
		return
	}
	bindReferenceResponse(w.Header(), p, knowledge.Name, nonces)
	w.WriteHeader(http.StatusNoContent)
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
