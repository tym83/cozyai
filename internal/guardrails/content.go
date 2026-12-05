package guardrails

import (
	"net/http"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/tym83/cozyai/internal/contentlog"
)

// ContentHandler exposes content only after identity, approval, decryption and
// durable audit succeed. Register it on a mutually authenticated TLS listener.
type ContentHandler struct {
	Auth   Auth
	Store  *contentlog.Store
	Grants contentlog.Authorizer
}

func (h ContentHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Rejected targets must not turn the metadata audit into a content channel.
	id := r.PathValue("id")
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id || len(validation.IsDNS1123Label(r.PathValue("tenant"))) != 0 {
		http.Error(w, "invalid content reference", http.StatusBadRequest)
		return
	}
	actor, err := h.Auth.Identity(r)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	plain, err := h.Store.Read(r.Context(), h.Grants, actor, r.PathValue("tenant"), r.PathValue("id"), r.URL.Query().Get("request"))
	if err != nil {
		_ = h.Store.Audit(r.Context(), "content.access.denied", actor, r.PathValue("tenant"), r.PathValue("id"))
		http.Error(w, "content access denied", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// #nosec G705 -- Authorized JSON content, served as application/json with nosniff; never HTML.
	_, _ = w.Write(plain)
}
