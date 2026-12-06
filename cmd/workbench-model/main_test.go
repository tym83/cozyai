package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func TestApprovalExport(t *testing.T) {
	for _, scenario := range []string{"ready", "stale-generation", "unscanned", "wrong-organization", "wrong-kind", "wrong-api", "unpersisted", "override-identity", "missing-justification", "trailing-data"} {
		t.Run(scenario, func(t *testing.T) {
			model := api.Model{TypeMeta: metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: "Model"}, ObjectMeta: metav1.ObjectMeta{Name: "credit-v3", Namespace: "tenant-bank-nonprod", UID: "persisted", Generation: 2}}
			model.Status.ObservedGeneration = 2
			model.Status.Phase = api.ModelReady
			model.Status.Digest = "sha256:" + strings.Repeat("a", 64)
			path := filepath.Join(t.TempDir(), "model.json")
			args := []string{"--mode=approval", "--scanned-model=" + path, "--organization=bank", "--tier=nonprod", "--justification=Reviewed evaluation"}
			switch scenario {
			case "stale-generation":
				model.Status.ObservedGeneration = 1
			case "unscanned":
				model.Status.Phase = ""
			case "wrong-organization":
				model.Namespace = "tenant-other-nonprod"
			case "wrong-kind":
				model.Kind = "ClusterModel"
			case "wrong-api":
				model.APIVersion = "untrusted/v1"
			case "unpersisted":
				model.UID = ""
			case "override-identity":
				args = append(args, "--name=another-model")
			case "missing-justification":
				args = args[:len(args)-1]
			}
			data, _ := json.Marshal(model)
			if scenario == "trailing-data" {
				data = append(data, []byte("{}")...)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			err := execute(args, &output)
			if scenario != "ready" {
				if err == nil || output.Len() != 0 {
					t.Fatal("unsafe approval exported", err, output.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(output.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			if payload["operation"] != "model-approve" || payload["desired"].(map[string]any)["digest"] != model.Status.Digest || payload["target"].(map[string]any)["name"] != model.Name {
				t.Fatal("scanned identity lost", payload)
			}
			for _, forbidden := range []string{"requester", "approver", "approved", "kind", "apiVersion"} {
				if _, ok := payload[forbidden]; ok {
					t.Fatal("export minted approval authority", forbidden)
				}
			}
		})
	}
}
