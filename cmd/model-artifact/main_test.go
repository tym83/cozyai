package main

import (
	"bytes"
	"github.com/tym83/cozyai/internal/modelartifact"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyCommand(t *testing.T) {
	root := t.TempDir()
	metadata := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(filepath.Join(root, "model.safetensors"), []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := modelartifact.Build(root)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := m.Digest()
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metadata, b, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"--root", root, "--manifest", metadata, "--digest", digest}
	if err := run(args, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "evil.py"), []byte("code"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(args, &out); err == nil {
		t.Fatal("extra code accepted")
	}
	if err := run([]string{"--root", root, "--manifest", metadata}, &out); err == nil {
		t.Fatal("missing digest accepted")
	}
}
