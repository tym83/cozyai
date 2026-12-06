package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

func TestPrivateConfigAndBoundedInput(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
		valid      bool
	}{
		{"valid", `{"endpoint":"https://source.example"}`, 0o600, true},
		{"public", `{"endpoint":"https://source.example"}`, 0o644, false},
		{"extra", `{"endpoint":"https://source.example","groups":["admin"]}`, 0o600, false},
		{"trailing", `{} {}`, 0o600, false},
		{"large", string(make([]byte, 16385)), 0o600, false},
	} {
		name := filepath.Join(dir, tc.name)
		if err := os.WriteFile(name, []byte(tc.body), tc.mode); err != nil {
			t.Fatal(err)
		}
		var cfg connectors.UploadConfig
		err := decodeFile(name, &cfg)
		if (err == nil) != tc.valid {
			t.Fatalf("%s: accepted=%v", tc.name, err == nil)
		}
	}
	if _, err := readFile(dir, 100, 0); err == nil {
		t.Fatal("directory accepted")
	}
	if _, err := readFile(filepath.Join(dir, "valid"), 1, 0); err == nil {
		t.Fatal("limit ignored")
	}
}

func TestCLIRejectsIncompleteInputsWithoutOutput(t *testing.T) {
	for _, args := range [][]string{nil, {"--file", "missing"}, {"--config", "missing", "--credentials", "missing", "--file", "missing"}, {"--token", "never-print"}} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out); err == nil || out.Len() != 0 {
			t.Fatal("invalid invocation succeeded or leaked output")
		}
	}
}
