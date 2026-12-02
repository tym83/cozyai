package model

import (
	"encoding/json"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"strings"
	"testing"
)

func TestDecodeResult(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	prefix := "s3://models/models/sha256/" + digest[7:] + "/"
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		valid  bool
	}{
		{"valid", func(map[string]any) {}, true},
		{"forged approval", func(m map[string]any) { m["approvedBy"] = "admin" }, false},
		{"foreign bucket", func(m map[string]any) { m["storageURI"] = "s3://foreign/weights/" }, false},
		{"missing scan", func(m map[string]any) { delete(m, "scan") }, false},
		{"bad digest", func(m map[string]any) { m["digest"] = "sha256:bad" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]any{"digest": digest, "storageURI": prefix + "weights/", "manifestURI": prefix + "manifest.json", "aibomURI": prefix + "bom.json", "sizeBytes": 1, "scan": map[string]any{"result": "Passed", "scanner": "modelscan"}}
			tc.mutate(m)
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			_, err = DecodeResult(string(b), "models", api.ModelSpec{})
			if (err == nil) != tc.valid {
				t.Fatalf("unexpected result %v", err)
			}
			if tc.valid {
				_, err = DecodeResult(string(b), "models", api.ModelSpec{Signing: &api.ModelSigning{Required: true, Identity: "signer"}})
				if err == nil {
					t.Fatal("missing required signature accepted")
				}
			}
		})
	}
}
