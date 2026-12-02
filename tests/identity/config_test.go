package identity_test

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func render(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	if _, e := exec.LookPath("helm"); e != nil {
		t.Skip("helm required")
	}
	return exec.Command("helm", append([]string{"template", "identity", "../../charts/cozyai-platform"}, args...)...).CombinedOutput()
}
func TestCorporateRealm(t *testing.T) {
	b, e := render(t, "--set", "identity.keycloak.enabled=true", "--set", "identity.keycloak.url=https://bank.example")
	if e != nil {
		t.Fatalf("%s: %v", b, e)
	}
	found := false
	for _, doc := range strings.Split(string(b), "\n---") {
		var v struct {
			Kind string
			Data map[string]string
		}
		if yaml.Unmarshal([]byte(doc), &v) != nil {
			continue
		}
		if raw := v.Data["realm.json"]; raw != "" {
			found = true
			var r map[string]any
			if e = json.Unmarshal([]byte(raw), &r); e != nil {
				t.Fatal(e)
			}
			if r["scimApiEnabled"] != true || r["browserFlow"] != "cozyai-mfa" || r["accessTokenLifespan"] != float64(300) {
				t.Fatal("realm security policy missing")
			}
			flows := r["authenticationFlows"].([]any)
			for _, flow := range flows {
				m := flow.(map[string]any)
				otp := false
				for _, ex := range m["authenticationExecutions"].([]any) {
					e := ex.(map[string]any)
					if e["authenticator"] == "auth-otp-form" && e["requirement"] == "REQUIRED" {
						otp = true
					}
				}
				if !otp {
					t.Fatal("MFA bypass")
				}
			}
			for _, c := range r["clients"].([]any) {
				if c.(map[string]any)["clientId"] == "cozyai" {
					for _, scope := range c.(map[string]any)["defaultClientScopes"].([]any) {
						if scope == "acr" {
							t.Fatal("default ACR mapper can overwrite enforced assurance")
						}
					}
				}
				if c.(map[string]any)["directAccessGrantsEnabled"] != false {
					t.Fatal("password grant bypass")
				}
			}
		}
	}
	if !found {
		t.Fatal("realm config missing")
	}
}
func TestUnsafeChartConfig(t *testing.T) {
	for _, args := range [][]string{
		{"--set", "identity.keycloak.enabled=true", "--set", "identity.keycloak.url=http://bank.example"},
		{"--set", "identity.enabled=true", "--set", "identity.spiffe.example=missing-cert"},
		{"--set", "openbao.enabled=true"},
		{"--set", "openbao.enabled=true", "--set", "openbao.seal=shamir"},
	} {
		if b, e := render(t, args...); e == nil {
			t.Fatalf("unsafe configuration rendered: %s", b)
		}
	}
}

func TestExternalSeals(t *testing.T) {
	for _, seal := range []string{"kmip", "awskms", "azurekeyvault", "gcpckms", "transit"} {
		t.Run(seal, func(t *testing.T) {
			b, e := render(t, "--set", "openbao.enabled=true", "--set", "openbao.seal="+seal, "--set", "openbao.secretEnvironment[0].envName=BAO_SEAL_TYPE", "--set", "openbao.secretEnvironment[0].secretName=bank-kms", "--set", "openbao.secretEnvironment[0].secretKey=seal")
			if e != nil {
				t.Fatalf("%s: %v", b, e)
			}
			for _, required := range []string{"kind: HelmRelease", `seal "` + seal + `" {`, "tls_min_version", "replicas: 3", "bank-kms"} {
				if !strings.Contains(string(b), required) {
					t.Errorf("missing %s", required)
				}
			}
		})
	}
}

func TestMTLSRetainsWorkerIngress(t *testing.T) {
	b, e := render(t, "--set", "identity.enabled=true", "--set", "identity.tlsSecret=bank-tls")
	if e != nil {
		t.Fatalf("%s: %v", b, e)
	}
	for _, want := range []string{"port: 8443", "path: /v2", "path: /internal/meter/v1/intervals"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s", want)
		}
	}
}
