package connectors

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sharePointCredential(identity string) Credential {
	payload, _ := json.Marshal(map[string]any{"oid": identity, "scp": "AllSites.Read", "exp": time.Now().Add(time.Hour).Unix()})
	return Credential{AccessKey: identity, SecretKey: "fixture." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"}
}

func sharePointFixture(t *testing.T, handler http.Handler) (*SharePoint, string, string) {
	t.Helper()
	reader := sharePointCredential("00000000-0000-4000-8000-000000000001")
	group := sharePointCredential("00000000-0000-4000-8000-000000000002")
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	source, err := NewSharePoint(SharePointConfig{Endpoint: server.URL + "/sites/fixture", ListID: "00000000-0000-4000-8000-000000000003", Tenant: "bank", KnowledgeBase: "kb", Reader: reader, Groups: map[string]Credential{"/risk": group}}, server.Client().Transport.(*http.Transport))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.Close)
	return source, "Bearer " + reader.SecretKey, "Bearer " + group.SecretKey
}

func sharePointPage(id int) map[string]any {
	return map[string]any{"Id": id, "FileSystemObjectType": 0, "File": map[string]any{"ETag": "version-one", "Name": "fixture.md", "Length": "14", "Exists": true}}
}

func TestSharePointActualDownloadAuthorization(t *testing.T) {
	for _, mode := range []string{"allowed", "revoked", "expired", "metadata-only", "changed", "redirect", "oversized", "partial"} {
		t.Run(mode, func(t *testing.T) {
			var downloads, reads atomic.Int64
			var reader, group string
			source, r, g := sharePointFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authorization := r.Header.Get("Authorization")
				if r.Method != http.MethodGet || authorization != reader && authorization != group {
					t.Error("invalid source identity")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				isGroup := authorization == group
				download := strings.HasSuffix(r.URL.Path, "/File/$value")
				if isGroup && (mode == "revoked" || mode == "metadata-only" && download) {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if isGroup && mode == "expired" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if download && mode == "redirect" {
					w.Header().Set("Location", "https://foreign.invalid/private")
					w.WriteHeader(http.StatusFound)
					return
				}
				if download && mode == "partial" {
					w.WriteHeader(http.StatusPartialContent)
				}
				if download {
					if !isGroup {
						downloads.Add(1)
					}
					body := "public fixture"
					if mode == "oversized" {
						body = strings.Repeat("x", MaxSourceBytes+1)
					}
					_, _ = w.Write([]byte(body))
					return
				}
				page := sharePointPage(42)
				if !isGroup {
					reads.Add(1)
				}
				if mode == "changed" && reads.Load() >= 2 {
					page["File"].(map[string]any)["ETag"] = "version-two"
				}
				_ = json.NewEncoder(w).Encode(page)
			}))
			reader, group = r, g
			snapshot, err := source.Fetch(t.Context(), confluenceKey("42"), "version-one")
			switch mode {
			case "allowed":
				if err != nil || string(snapshot.Bytes) != "public fixture" || len(snapshot.ACL.Groups) != 1 || snapshot.Format != "md" || len(snapshot.SHA256) != 64 {
					t.Fatal("invalid snapshot", err)
				}
			case "revoked", "metadata-only":
				if err != nil || len(snapshot.Bytes) != 0 || len(snapshot.ACL.Groups) != 0 || downloads.Load() != 0 {
					t.Fatal("download denial ignored", err)
				}
			default:
				if err == nil {
					t.Fatal("unsafe source response accepted")
				}
			}
		})
	}
}

func TestSharePointDiscoveryUsesDurableIDs(t *testing.T) {
	var requests atomic.Int64
	source, _, _ := sharePointFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("$orderby") != "Id asc" || r.URL.Query().Get("$top") != "250" {
			t.Error("unbounded inventory")
		}
		items := []any{}
		if r.URL.Query().Get("$filter") == "Id gt 0" {
			items = []any{sharePointPage(9), sharePointPage(42)}
		} else if r.URL.Query().Get("$filter") != "Id gt 42" {
			t.Error("checkpoint ignored")
		}
		// Never follow a source-supplied next link, even if it points off origin.
		_ = json.NewEncoder(w).Encode(map[string]any{"value": items, "odata.nextLink": "https://foreign.invalid/private"})
	}))
	refs, next, err := source.Discover(t.Context(), "", 1000)
	if err != nil || len(refs) != 2 || next != confluenceKey("42") {
		t.Fatal("invalid inventory", err)
	}
	refs, next, err = source.Discover(t.Context(), next, 1000)
	if err != nil || len(refs) != 0 || next != "" || requests.Load() != 2 {
		t.Fatal("inventory did not finish", err)
	}
	if _, _, err = source.Discover(t.Context(), "../foreign", 1000); err == nil || requests.Load() != 2 {
		t.Fatal("invalid cursor reached source")
	}
}

func TestSharePointDelegatedTokenGuard(t *testing.T) {
	credential := sharePointCredential("00000000-0000-4000-8000-000000000001")
	if !delegatedSharePointToken(credential) {
		t.Fatal("valid delegated fixture rejected")
	}
	for _, claims := range []map[string]any{
		{"oid": credential.AccessKey, "roles": []string{"Sites.Read.All"}, "exp": time.Now().Add(time.Hour).Unix()},
		{"oid": credential.AccessKey, "scp": "AllSites.Read", "exp": time.Now().Unix()},
		{"oid": "other", "scp": "AllSites.Read", "exp": time.Now().Add(time.Hour).Unix()},
		{"oid": credential.AccessKey, "scp": "AllSites.FullControl", "exp": time.Now().Add(time.Hour).Unix()},
	} {
		payload, _ := json.Marshal(claims)
		candidate := credential
		candidate.SecretKey = "fixture." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
		if delegatedSharePointToken(candidate) {
			t.Fatal("unsafe delegated token accepted")
		}
	}
}

func TestSharePointRejectsMalformedInventory(t *testing.T) {
	for _, mode := range []string{"duplicate", "unsorted", "missing-revision", "wrong-kind", "missing-array"} {
		t.Run(mode, func(t *testing.T) {
			source, _, _ := sharePointFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				first, second := sharePointPage(9), sharePointPage(42)
				switch mode {
				case "duplicate":
					second["Id"] = 9
				case "unsorted":
					first["Id"] = 50
				case "missing-revision":
					first["File"].(map[string]any)["ETag"] = ""
				case "wrong-kind":
					first["FileSystemObjectType"] = 2
				case "missing-array":
					_, _ = w.Write([]byte(`{}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{first, second}})
			}))
			if _, _, err := source.Discover(t.Context(), "", 1000); err == nil {
				t.Fatal("unsafe inventory accepted")
			}
		})
	}
}
