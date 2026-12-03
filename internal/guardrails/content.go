package guardrails

import (
	"net/http"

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
	_, _ = w.Write(plain)
}
