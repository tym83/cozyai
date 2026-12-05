package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUploadEncryptedVersionedLanding(t *testing.T) {
	for _, mode := range []string{"success", "suspended", "unversioned", "unencrypted", "denied", "retry", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			writes := 0
			body := []byte("public fixture")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.Header.Get("Authorization"), "Credential=uploader/") {
					t.Error("uploader identity missing")
				}
				if r.Method == http.MethodGet && r.URL.Query().Has("versioning") {
					status := "Enabled"
					if mode == "suspended" {
						status = "Suspended"
					}
					_, _ = fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", status)
					return
				}
				if r.Method != http.MethodPut {
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writes++
				if !strings.HasPrefix(r.URL.Path, "/documents/uploads/") || !strings.HasSuffix(r.URL.Path, ".md") {
					t.Error("write escaped prefix")
				}
				if r.Header.Get("X-Amz-Acl") != "" || r.Header.Get("X-Amz-Tagging") != "" || r.Header.Get("X-Amz-Meta-Groups") != "" {
					t.Error("uploader granted ACL")
				}
				if r.Header.Get("X-Amz-Server-Side-Encryption") != "aws:kms" || r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id") != "organization-key" {
					t.Error("missing SSE-KMS")
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil || string(payload) != string(body) {
					t.Error("upload changed content", err)
				}
				switch mode {
				case "denied":
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
					return
				case "retry":
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprint(w, "<Error><Code>SlowDown</Code></Error>")
					return
				case "redirect":
					w.Header().Set("Location", "https://foreign.example/object")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				if mode != "unencrypted" {
					w.Header().Set("X-Amz-Server-Side-Encryption", "aws:kms")
				}
				if mode != "unversioned" {
					w.Header().Set("X-Amz-Version-Id", "revision-1")
				}
				w.Header().Set("ETag", `"etag"`)
			}))
			defer server.Close()
			cfg := UploadConfig{Endpoint: server.URL, Region: "test", Bucket: "documents", Prefix: "uploads/", KMSKey: "organization-key"}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			receipt, err := Upload(ctx, cfg, Credential{AccessKey: "uploader", SecretKey: "private"}, "md", body, server.Client().Transport.(*http.Transport))
			if mode == "success" {
				sum := sha256.Sum256(body)
				if err != nil || receipt.Revision != "revision-1" || receipt.SHA256 != hex.EncodeToString(sum[:]) || !strings.HasPrefix(receipt.Key, "uploads/") {
					t.Fatal("missing receipt", err)
				}
			} else if err == nil || receipt != (UploadReceipt{}) {
				t.Fatal("unsafe upload succeeded")
			}
			expected := 1
			if mode == "suspended" {
				expected = 0
			}
			if writes != expected {
				t.Fatalf("write replay: got %d want %d", writes, expected)
			}
		})
	}
}

func TestUploadRejectsUnsafeInputBeforeNetwork(t *testing.T) {
	good := UploadConfig{Endpoint: "https://source.example", Region: "test", Bucket: "documents", Prefix: "uploads/", KMSKey: "key"}
	cred := Credential{AccessKey: "user", SecretKey: "secret"}
	for _, change := range []func(*UploadConfig){
		func(c *UploadConfig) { c.Endpoint = "http://source.example" },
		func(c *UploadConfig) { c.Endpoint = "https://user:secret@source.example" },
		func(c *UploadConfig) { c.Endpoint += "?secret=value" },
		func(c *UploadConfig) { c.Prefix = "" },
		func(c *UploadConfig) { c.Prefix = "/uploads/" },
		func(c *UploadConfig) { c.Prefix = "uploads/../" },
		func(c *UploadConfig) { c.KMSKey = "" },
	} {
		cfg := good
		change(&cfg)
		if _, err := Upload(t.Context(), cfg, cred, "md", []byte("fixture"), nil); err == nil {
			t.Fatal("unsafe config accepted")
		}
	}
	for _, data := range [][]byte{nil, make([]byte, MaxSourceBytes+1)} {
		if _, err := Upload(t.Context(), good, cred, "md", data, nil); err == nil {
			t.Fatal("unbounded payload accepted")
		}
	}
	if _, err := Upload(t.Context(), good, cred, "exe", []byte("fixture"), nil); err == nil {
		t.Fatal("unsupported format accepted")
	}
}
