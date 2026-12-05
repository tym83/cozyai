package orgpolicy

import (
	"os/exec"
	"strings"
	"testing"
)

func TestDedicatedGatewayHelm(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm unavailable")
	}
	cmd := exec.CommandContext(t.Context(), "helm", "template", "test", "../../charts/cozyai-platform", "--namespace", "cozy-ai", "--set", "gateway.dedicated.tenant-acme-prod.ingress.enabled=false")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	text := string(out)
	for _, want := range []string{"name: cozyai-gw-tenant-acme-prod", `"organizationTenant":"tenant-acme-prod"`, "serviceAccountName: cozyai-gateway"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s", want)
		}
	}
	// Each instance must use its own pod selector and configuration volume.
	if strings.Count(text, "configMap: {name: cozyai-gw-tenant-acme-prod}") != 1 {
		t.Fatal("dedicated configuration not isolated")
	}
	if strings.Count(text, "selector: {app.kubernetes.io/name: cozyai-gw-tenant-acme-prod}") != 1 {
		t.Fatal("dedicated service selector not isolated")
	}
}
