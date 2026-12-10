// Package health provides an identifiable liveness response for platform services.
package health

import (
	"encoding/json"
	"net/http"
)

// Identity prevents a proxy's generic 200 response from passing service smoke tests.
func Identity(component string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Component string `json:"component"`
			Status    string `json:"status"`
		}{component, "ok"})
	}
}
