package modelartifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerificationRejectsTampering(t *testing.T) {
	for _, mutation := range []string{"replace", "extra", "remove", "symlink"} {
		t.Run(mutation, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "model.safetensors")
			if err := os.WriteFile(p, []byte("weights"), 0600); err != nil {
				t.Fatal(err)
			}
			m, err := Build(dir)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := m.Digest()
			if err != nil {
				t.Fatal(err)
			}
			if err := Verify(dir, m, digest); err != nil {
				t.Fatal(err)
			}
			switch mutation {
			case "replace":
				err = os.WriteFile(p, []byte("changed"), 0600)
			case "extra":
				err = os.WriteFile(filepath.Join(dir, "evil.py"), []byte("code"), 0600)
			case "remove":
				err = os.Remove(p)
			case "symlink":
				err = os.Symlink(p, filepath.Join(dir, "link"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if Verify(dir, m, digest) == nil {
				t.Fatal("tampering accepted")
			}
		})
	}
}
func TestCanonicalPaths(t *testing.T) {
	for _, p := range []string{"../escape", "/absolute", "a/../b", "a\\b", "a\nb", "."} {
		t.Run(p, func(t *testing.T) {
			m := Manifest{Files: []File{{Path: p, SHA256: strings.Repeat("0", 64)}}}
			if _, err := m.Digest(); err == nil {
				t.Fatal("unsafe path accepted")
			}
		})
	}
}
func TestPolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		trust bool
		want  bool
	}{{"model.py", false, false}, {"model.py", true, true}, {"model.pkl", true, false}, {"model.bin", false, false}, {"config.json", false, true}} {
		t.Run(tc.name+strings.Repeat("t", btoi(tc.trust)), func(t *testing.T) {
			m := Manifest{Files: []File{{Path: "weights.safetensors", SHA256: strings.Repeat("0", 64)}, {Path: tc.name, SHA256: strings.Repeat("0", 64)}}}
			if got := m.ValidatePolicy("safetensors", tc.trust) == nil; got != tc.want {
				t.Fatalf("accepted=%v", got)
			}
		})
	}
}
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestDigestIsOrderIndependent(t *testing.T) {
	a := File{Path: "a", SHA256: strings.Repeat("0", 64)}
	b := File{Path: "b", SHA256: strings.Repeat("1", 64)}
	left, err := (Manifest{Files: []File{a, b}}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	right, err := (Manifest{Files: []File{b, a}}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if left != right {
		t.Fatal("order changes content address")
	}
	if _, err := (Manifest{Files: []File{a, a}}).Digest(); err == nil {
		t.Fatal("duplicate accepted")
	}
}

func TestClassicalSerializationPolicy(t *testing.T) {
	for _, tc := range []struct {
		format, file string
		valid        bool
	}{
		{"onnx", "model/1/model.onnx", true},
		{"xgboost", "model/1/xgboost.json", true},
		{"xgboost", "model/1/xgboost.ubj", true},
		{"sklearn", "model/1/checkpoint.tl", true},
		{"sklearn", "model/1/model.pkl", false},
		{"xgboost", "model/1/model.pkl", false},
		{"safetensors", "model/1/model.onnx", false},
		{"gguf", "model.gguf", true},
		{"gguf", "arbitrary.gguf", false},
	} {
		t.Run(tc.format+tc.file, func(t *testing.T) {
			m := Manifest{Files: []File{{Path: tc.file, SHA256: strings.Repeat("a", 64)}}}
			if tc.format == "onnx" || tc.format == "xgboost" || tc.format == "sklearn" {
				m.Files = append(m.Files, File{Path: "model/config.pbtxt", SHA256: strings.Repeat("b", 64)})
			}
			if got := m.ValidatePolicy(tc.format, false) == nil; got != tc.valid {
				t.Fatalf("accepted=%v", got)
			}
		})
	}
}
