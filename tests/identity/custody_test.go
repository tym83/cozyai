package identity_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func custodyValues() map[string]any {
	instances := map[string]any{}
	for _, tenant := range []string{"tenant-blue", "tenant-green"} {
		instances[tenant] = map[string]any{
			"seal": "transit", "sealKeyID": "bank-" + tenant, "tlsSecret": tenant + "-tls", "sealCredentialsSecret": "",
			"secretEnvironment": []any{map[string]string{"envName": "BAO_TOKEN", "secretName": tenant + "-seal", "secretKey": "token"}},
		}
	}
	return map[string]any{"openbao": map[string]any{"tenantInstances": instances}}
}
func renderValues(t *testing.T, v any) ([]byte, error) {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	file := filepath.Join(t.TempDir(), "values.json")
	if e = os.WriteFile(file, b, 0600); e != nil {
		t.Fatal(e)
	}
	return render(t, "-f", file)
}
func TestTenantSealIsolation(t *testing.T) {
	b, e := renderValues(t, custodyValues())
	if e != nil {
		t.Fatalf("%s: %v", b, e)
	}
	releases := map[string]bool{}
	for _, doc := range strings.Split(string(b), "\n---") {
		var obj struct {
			Kind     string
			Metadata struct {
				Name   string
				Labels map[string]string
			}
			Spec struct {
				ReleaseName string `json:"releaseName"`
				Values      struct {
					FullnameOverride string `json:"fullnameOverride"`
					Server           struct {
						HA struct{ Raft struct{ Config string } }
					}
				}
			}
		}
		if e = yaml.Unmarshal([]byte(doc), &obj); e != nil {
			t.Fatal(e)
		}
		if obj.Kind != "HelmRelease" {
			continue
		}
		tenant := obj.Metadata.Labels["ai.aenix.io/tenant"]
		if releases[obj.Metadata.Name] || tenant == "" {
			t.Fatal("shared or unattributed release")
		}
		releases[obj.Metadata.Name] = true
		if obj.Spec.ReleaseName != obj.Metadata.Name || obj.Spec.Values.FullnameOverride != obj.Metadata.Name {
			t.Fatal("unstable workload name")
		}
		conf := obj.Spec.Values.Server.HA.Raft.Config
		if !strings.Contains(conf, `key_name = "bank-`+tenant+`"`) || !strings.Contains(conf, "https://"+obj.Metadata.Name+"-0."+obj.Metadata.Name+"-internal:8200") {
			t.Fatalf("wrong custody config: %s", conf)
		}
	}
	if len(releases) != 2 {
		t.Fatalf("got %d tenant releases", len(releases))
	}
}
func TestRejectSharedAndOverriddenTenantKeys(t *testing.T) {
	for _, mode := range []string{"duplicate", "environment override", "missing key", "missing credentials", "invalid tenant"} {
		t.Run(mode, func(t *testing.T) {
			v := custodyValues()
			instances := v["openbao"].(map[string]any)["tenantInstances"].(map[string]any)
			blue := instances["tenant-blue"].(map[string]any)
			switch mode {
			case "duplicate":
				blue["sealKeyID"] = "bank-tenant-green"
			case "environment override":
				blue["secretEnvironment"] = []any{map[string]string{"envName": "VAULT_TRANSIT_SEAL_KEY_NAME", "secretName": "other", "secretKey": "key"}}
			case "missing key":
				delete(blue, "sealKeyID")
			case "missing credentials":
				delete(blue, "secretEnvironment")
			case "invalid tenant":
				instances["kube-system"] = blue
				delete(instances, "tenant-blue")
			}
			if out, e := renderValues(t, v); e == nil {
				t.Fatalf("unsafe profile accepted: %s", out)
			}
		})
	}
}
func TestBootstrapRejectsTenantBeforeRemoteCalls(t *testing.T) {
	for _, tenant := range []string{"", "kube-system", "tenant-", "tenant-x-", "tenant-x/y", "tenant-x\n", strings.Repeat("tenant-x", 9)} {
		t.Run(tenant, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\nprintf '%s\\n' called >> \"$CALL_LOG\"\nexit 1\n"
			if e := os.WriteFile(filepath.Join(dir, "bao"), []byte(fake), 0700); e != nil {
				t.Fatal(e)
			}
			c := exec.Command("sh", "../../scripts/identity/openbao-bootstrap.sh")
			c.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALL_LOG="+log, "BAO_ADDR=https://bank.example", "BAO_TOKEN=test-only", "TENANT="+tenant)
			if out, e := c.CombinedOutput(); e == nil {
				t.Fatalf("bad tenant accepted: %s", out)
			}
			if _, e := os.Stat(log); !os.IsNotExist(e) {
				t.Fatal("remote command ran before tenant validation")
			}
		})
	}
}
