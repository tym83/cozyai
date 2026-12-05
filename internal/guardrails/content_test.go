package guardrails

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContentRejectsUnstructuredAuditReferences(t *testing.T) {
	for _, tc := range []struct{ tenant, id string }{
		{"tenant-bank-prod", "4111111111111111"},
		{"tenant-bank-prod", "private@example.org"},
		{"tenant-bank-prod", strings.Repeat("private-content", 100)},
		{"tenant-bank-prod", "{6ba7b810-9dad-11d1-80b4-00c04fd430c8}"},
		{"private@example.org", "6ba7b810-9dad-11d1-80b4-00c04fd430c8"},
		{"tenant-bank/other", "6ba7b810-9dad-11d1-80b4-00c04fd430c8"},
	} {
		// Nil dependencies prove validation precedes identity, DB and audit access.
		handler := ContentHandler{}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.SetPathValue("tenant", tc.tenant)
		req.SetPathValue("id", tc.id)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("unstructured reference accepted")
		}
		if strings.Contains(response.Body.String(), tc.id) || strings.Contains(response.Body.String(), tc.tenant) {
			t.Fatal("invalid reference echoed")
		}
	}
}
