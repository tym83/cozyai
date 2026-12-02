// Package modelartifact defines content-addressed model manifests shared by
// download verification and serving init containers.
package modelartifact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// File is a regular file relative to the model root.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type Manifest struct {
	Files []File `json:"files"`
}

// Canonical rejects ambiguous paths and serializes sorted file entries.
func (m Manifest) Canonical() ([]byte, error) {
	files := append([]File(nil), m.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if len(files) == 0 {
		return nil, fmt.Errorf("empty model manifest")
	}
	for i, f := range files {
		if !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, "\\\x00\r\n") {
			return nil, fmt.Errorf("invalid model path %q", f.Path)
		}
		if i > 0 && files[i-1].Path == f.Path {
			return nil, fmt.Errorf("duplicate model path %q", f.Path)
		}
		digest, err := hex.DecodeString(f.SHA256)
		if err != nil || len(digest) != sha256.Size || strings.ToLower(f.SHA256) != f.SHA256 || f.Size < 0 {
			return nil, fmt.Errorf("invalid digest or size for %q", f.Path)
		}
	}
	return json.Marshal(Manifest{Files: files})
}

func (m Manifest) Digest() (string, error) {
	b, err := m.Canonical()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("sha256:%x", sum), nil
}

// Build rejects links and special files. Callers must finish downloading before
// building the manifest, and keep the directory private until verification ends.
func Build(root string) (Manifest, error) {
	var m Manifest
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular model file %q", p)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		m.Files = append(m.Files, File{Path: filepath.ToSlash(rel), SHA256: hex.EncodeToString(h.Sum(nil)), Size: n})
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	_, err = m.Canonical()
	return m, err
}

// Verify anchors both the manifest and every file to a controller-approved
// digest. Extra files are rejected, including executable files added later.
func Verify(root string, m Manifest, expected string) error {
	digest, err := m.Digest()
	if err != nil {
		return err
	}
	if digest != expected {
		return fmt.Errorf("manifest digest mismatch")
	}
	actual, err := Build(root)
	if err != nil {
		return err
	}
	got, err := actual.Digest()
	if err != nil {
		return err
	}
	if got != expected {
		return fmt.Errorf("model files differ from approved manifest")
	}
	return nil
}

// ValidatePolicy is a conservative file allow-list, not a substitute for
// ModelScan. Executable Python is permitted only by digest-bound approval.
// Pickle weights remain forbidden even when remote Python is approved.
func (m Manifest) ValidatePolicy(format string, trustRemoteCode bool) error {
	if _, err := m.Canonical(); err != nil {
		return err
	}
	weights := 0
	classical := format == "onnx" || format == "xgboost" || format == "sklearn"
	for _, f := range m.Files {
		if path.Base(f.Path) == "LICENSE" || path.Base(f.Path) == ".gitattributes" {
			continue
		}
		ext := strings.ToLower(path.Ext(f.Path))
		if format == "xgboost" && path.Base(f.Path) == "xgboost.json" {
			weights++
			continue
		}
		if format == "sklearn" && path.Base(f.Path) == "checkpoint.tl" {
			weights++
			continue
		}
		switch ext {
		case ".safetensors", ".gguf":
			if format == "gguf" && f.Path != "model.gguf" {
				return fmt.Errorf("GGUF weights must be named model.gguf")
			}
			if ext != "."+format {
				return fmt.Errorf("weight format mismatch: %s", f.Path)
			}
			weights++
		case ".ubj":
			if format != "xgboost" {
				return fmt.Errorf("unexpected XGBoost file")
			}
			weights++
		case ".pbtxt":
			if !classical || path.Base(f.Path) != "config.pbtxt" {
				return fmt.Errorf("unexpected Triton configuration")
			}
		case ".onnx":
			if format != "onnx" {
				return fmt.Errorf("unexpected ONNX file")
			}
			weights++
		case ".json", ".txt", ".md", ".model", ".tiktoken", ".sig", ".jinja", ".jinja2":
		case ".py":
			if !trustRemoteCode {
				return fmt.Errorf("unapproved executable code: %s", f.Path)
			}
		default:
			return fmt.Errorf("unsupported model file: %s", f.Path)
		}
	}
	if weights == 0 {
		return fmt.Errorf("no supported model weights")
	}
	return nil
}
