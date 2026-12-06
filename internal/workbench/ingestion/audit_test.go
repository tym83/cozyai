package ingestion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tym83/cozyai/internal/audit"
)

func TestIngestionAuditDurabilityAndMetadata(t *testing.T) {
	dir := t.TempDir()
	sink, err := audit.New(dir, "https://audit.example", "never-log-token")
	if err != nil {
		t.Fatal(err)
	}
	record := ingestionAudit{sink: sink, job: Job{Tenant: "bank", Key: Key{KnowledgeUID: "kb-uid", Source: "confidential-source-name", Document: "private/customer.pdf"}, Revision: "private-source-version", Attempt: "attempt-123"}}
	if err = record.append("source-read"); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal("audit not persisted", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"never-log-token", "confidential-source-name", "private/customer.pdf", "private-source-version"} {
		if strings.Contains(string(data), secret) {
			t.Fatal("private source identity leaked")
		}
	}
	if !strings.Contains(string(data), "attempt-123") || !strings.Contains(string(data), "ingestion.source-read") {
		t.Fatal("correlation absent")
	}
	sink.MaxBytes = 1
	if err = record.append("upsert"); err == nil {
		t.Fatal("full durable spool accepted event")
	}
}

func TestIndexedDocumentSeparatesSourceIdentities(t *testing.T) {
	seen := map[string]bool{}
	for _, job := range []Job{
		{Tenant: "bank", Key: Key{"kb", "source1", "policy.pdf"}},
		{Tenant: "bank", Key: Key{"kb", "source2", "policy.pdf"}},
		{Tenant: "bank", Key: Key{"new-kb-uid", "source1", "policy.pdf"}},
		{Tenant: "other", Key: Key{"kb", "source1", "policy.pdf"}},
		{Tenant: "bank", Key: Key{"kb", "source1", "other.pdf"}},
	} {
		id := indexedDocument(job)
		if len(id) != 64 || seen[id] || indexedDocument(job) != id {
			t.Fatal("unstable or colliding source identity")
		}
		seen[id] = true
	}
}
