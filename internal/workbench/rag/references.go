package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"
)

// Reference authorization responses bind their decision to the server's
// authoritative context. They are metadata, not reusable authorization grants.
const (
	ReferenceKnowledgeHeader = "X-CozyAI-Knowledge-Base"
	ReferenceTenantHeader    = "X-CozyAI-Tenant"
	ReferenceSubjectHeader   = "X-CozyAI-Subject-SHA256"
	ReferenceNonceHeader     = "X-CozyAI-Authorization-Nonce"
)

// Reference binds saved evidence to its exact indexed text without retaining text
// or stale ACLs. Readers must obtain the complete set from trusted stored history,
// including uncited generation inputs; caller-selected subsets grant no authority.
type Reference struct {
	ID       string `json:"id"`
	Document string `json:"document"`
	SHA256   string `json:"sha256"`
}

// AuthorizeReferences checks current source ACLs and content across all replicas.
// It grants neither ownership of saved history nor permission to decrypt it.
func (q Qdrant) AuthorizeReferences(ctx context.Context, p Principal, kb string, refs []Reference, nowFunc func() time.Time) error {
	if len(refs) == 0 || len(refs) > 100 || nowFunc == nil {
		return ErrDenied
	}
	filter, err := Filter(p, kb, nowFunc())
	if err != nil {
		return err
	}
	expected := make(map[string]Reference, len(refs))
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		digest, decodeErr := hex.DecodeString(ref.SHA256)
		if ref.ID == "" || len(ref.ID) > 128 || ref.Document == "" || len(ref.Document) > 2048 || decodeErr != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != ref.SHA256 {
			return ErrDenied
		}
		if _, found := expected[ref.ID]; found {
			return ErrDenied
		}
		expected[ref.ID] = ref
		ids = append(ids, ref.ID)
	}
	conditions, ok := filter["must"].([]any)
	if !ok {
		return ErrDenied
	}
	filter["must"] = append(conditions, map[string]any{"has_id": ids})
	path, err := q.path("/points/scroll?consistency=all")
	if err != nil {
		return err
	}
	var response struct {
		Result struct {
			Points []struct {
				ID      string  `json:"id"`
				Payload payload `json:"payload"`
			} `json:"points"`
		} `json:"result"`
	}
	if err = q.Client.call(ctx, http.MethodPost, path, map[string]any{filterField: filter, limitField: len(refs), payloadField: true, vectorField: false}, &response); err != nil {
		return err
	}
	if ctx.Err() != nil || len(response.Result.Points) != len(refs) {
		return ErrDenied
	}
	now := nowFunc()
	for _, point := range response.Result.Points {
		ref, found := expected[point.ID]
		digest := sha256.Sum256([]byte(point.Payload.Text))
		if !found || ref.Document != point.Payload.Document || ref.SHA256 != hex.EncodeToString(digest[:]) || Authorize(p, kb, point.Payload.acl(), now) != nil {
			return ErrDenied
		}
		delete(expected, point.ID)
	}
	if len(expected) != 0 {
		return ErrDenied
	}
	return nil
}
