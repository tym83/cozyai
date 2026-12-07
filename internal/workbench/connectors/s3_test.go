package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestS3AuthoritativeGroupsAndVersions(t *testing.T) {
	for _, mode := range []string{"allowed", "revoked", "changed", "unversioned", "oversized", "unavailable", "empty"} {
		t.Run(mode, func(t *testing.T) {
			body := "public fixture"
			reads := 0
			heads := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/documents/policies/test.md" {
					t.Error("unexpected source path", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				identity := ""
				for _, key := range []string{"reader", "risk", "other"} {
					if strings.Contains(r.Header.Get("Authorization"), "Credential="+key+"/") {
						identity = key
					}
				}
				if identity == "" {
					t.Error("source request is unsigned")
					w.WriteHeader(http.StatusForbidden)
					return
				}
				revision := "v1"
				if mode == "unversioned" {
					revision = "null"
				}
				if r.Method == http.MethodHead && r.URL.Query().Get("versionId") == "" {
					heads++
					if mode == "changed" && heads >= 2 {
						revision = "v2"
					}
				}
				if r.Method == http.MethodGet && identity != "reader" {
					if mode == "unavailable" && identity == "risk" {
						<-r.Context().Done()
						return
					}
					if identity == "other" || mode == "revoked" {
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
						return
					}
					if r.Header.Get("Range") != "bytes=0-0" || r.URL.Query().Get("versionId") != "v1" {
						t.Error("group probe did not bind one-byte version read")
					}
				}
				size := len(body)
				if mode == "empty" {
					size = 0
				}
				if mode == "oversized" {
					size = MaxSourceBytes + 1
				}
				w.Header().Set("X-Amz-Version-Id", revision)
				w.Header().Set("ETag", `"etag"`)
				w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
				w.Header().Set("X-Amz-Meta-Groups", "admin") // Uploader-controlled metadata must never grant rights.
				w.Header().Set("Content-Length", strconv.Itoa(size))
				if r.Method == http.MethodHead {
					return
				}
				if identity != "reader" {
					w.Header().Set("Content-Length", "1")
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(body)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write([]byte(body[:1]))
					return
				}
				reads++
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			c := S3Config{Endpoint: server.URL, Region: "test", Bucket: "documents", Prefix: "policies/", Tenant: "tenant-bank", KnowledgeBase: "kb", Reader: Credential{AccessKey: "reader", SecretKey: "reader-secret"}, Groups: map[string]Credential{"risk": {AccessKey: "risk", SecretKey: "risk-secret"}, "other": {AccessKey: "other", SecretKey: "other-secret"}}}
			s, err := NewS3(c, server.Client().Transport.(*http.Transport))
			if err != nil {
				t.Fatal(err)
			}
			timeout := 5 * time.Second
			if mode == "unavailable" {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			result, err := s.Fetch(ctx, "policies/test.md", "v1")
			switch mode {
			case "allowed":
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256([]byte(body))
				if string(result.Bytes) != body || result.SHA256 != hex.EncodeToString(sum[:]) || len(result.ACL.Groups) != 1 || result.ACL.Groups[0] != "risk" || result.ACL.Tenant != "tenant-bank" || result.ACL.Document != "policies/test.md" {
					t.Fatal("content/authorization correlation failed", result.ACL)
				}
			case "revoked", "empty":
				if err != nil || len(result.Bytes) != 0 || len(result.ACL.Groups) != 0 || reads != 0 {
					t.Fatal("revoked document downloaded or granted", err)
				}
			default:
				if err == nil || len(result.Bytes) != 0 {
					t.Fatal("unsafe source accepted", mode)
				}
			}
			if _, err = s.Fetch(t.Context(), "outside/test.md", "v1"); err == nil {
				t.Fatal("source prefix escaped")
			}
		})
	}
}

func TestS3ConfigurationRejectsCredentialAndTLSFallback(t *testing.T) {
	base := S3Config{Endpoint: "https://s3.example", Region: "r", Bucket: "documents", Tenant: "tenant-bank", KnowledgeBase: "kb", Reader: Credential{AccessKey: "reader", SecretKey: "secret"}, Groups: map[string]Credential{"risk": {AccessKey: "risk", SecretKey: "secret"}}}
	for _, endpoint := range []string{"http://s3.example", "https://token@s3.example", "https://s3.example/path", "https://s3.example?credential=x"} {
		c := base
		c.Endpoint = endpoint
		if _, err := NewS3(c, nil); err == nil {
			t.Fatal("invalid endpoint accepted")
		}
	}
	c := base
	c.Groups = map[string]Credential{"risk": base.Reader}
	if _, err := NewS3(c, nil); err == nil {
		t.Fatal("reader identity substituted for group")
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://other.example/object", nil)
	response, err := (destinationTransport{host: "s3.example", base: http.DefaultTransport}).RoundTrip(req)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("cross-host credential forwarding allowed")
	}
}

func TestS3DiscoveryPagesBindCurrentVersions(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/documents/" {
			if r.URL.Query().Get("prefix") != "policies/" || r.URL.Query().Get("list-type") != "2" {
				t.Error("listing escaped configured scope")
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprint(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>documents</Name><IsTruncated>false</IsTruncated>`)
			if r.URL.Query().Get("start-after") == "" {
				_, _ = fmt.Fprint(w, `<Contents><Key>policies/a.md</Key><Size>1</Size></Contents><Contents><Key>policies/b.bin</Key><Size>1</Size></Contents>`)
			}
			_, _ = fmt.Fprint(w, `</ListBucketResult>`)
			return
		}
		if r.Method != http.MethodHead || r.URL.Path != "/documents/policies/a.md" {
			t.Error("unexpected discovery operation", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Length", "1")
		w.Header().Set("X-Amz-Version-Id", "current-v1")
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"etag"`)
	}))
	defer server.Close()
	s, err := NewS3(S3Config{Endpoint: server.URL, Region: "r", Bucket: "documents", Prefix: "policies/", Tenant: "tenant-bank", KnowledgeBase: "kb", Reader: Credential{AccessKey: "reader", SecretKey: "secret"}, Groups: map[string]Credential{"risk": {AccessKey: "risk", SecretKey: "secret"}}}, server.Client().Transport.(*http.Transport))
	if err != nil {
		t.Fatal(err)
	}
	refs, next, err := s.Discover(t.Context(), "", 2)
	if err != nil || len(refs) != 1 || refs[0].Revision != "current-v1" || next != "policies/b.bin" {
		t.Fatal("discovery did not bind versions/cursor", refs, next, err)
	}
	refs, next, err = s.Discover(t.Context(), next, 2)
	if err != nil || len(refs) != 0 || next != "" {
		t.Fatal("inventory did not finish", refs, next, err)
	}
	if _, _, err = s.Discover(t.Context(), "other/key", 2); err == nil {
		t.Fatal("foreign cursor accepted")
	}
}
