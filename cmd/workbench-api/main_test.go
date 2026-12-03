package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuditConfiguration(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("audit-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"", "http://audit.example", "https://user:secret@audit.example", "https://audit.example?token=secret", "https://audit.example#fragment"} {
		if _, err := newAudit(t.TempDir(), endpoint, token); err == nil {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	if _, err := newAudit(t.TempDir(), "https://audit.example/cozyai", token); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("token\nInjected"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newAudit(t.TempDir(), "https://audit.example", token); err == nil {
		t.Fatal("accepted multiline token")
	}
	if _, err := newAudit(token, "https://audit.example", token); err == nil {
		t.Fatal("accepted unavailable spool")
	}
}
