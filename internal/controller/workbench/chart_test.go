package workbench

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A local chart archive makes this test hermetic. CI fetches the pinned upstream
// chart; offline runs use the same mirrored archive supplied by the operator.
func TestJupyterChartRender(t *testing.T) {
	chart := os.Getenv("COZYAI_JUPYTER_CHART")
	if chart == "" {
		t.Skip("COZYAI_JUPYTER_CHART is required for upstream chart compatibility")
	}
	dir := t.TempDir()
	values := filepath.Join(dir, "values.json")
	data, err := json.Marshal(notebookValues(notebook(), []any{}))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(values, data, 0o600); err != nil {
		t.Fatal(err)
	}
	chart, err = filepath.Abs(chart)
	if err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // The absolute fixture chart path cannot become a flag and is passed without a shell.
	cmd := exec.CommandContext(t.Context(), "helm", "template", "notebooks", chart, "--namespace", "tenant-bank", "-f", values)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "registry.example/hub@sha256:") {
		t.Fatal("digest image not rendered")
	}
	if strings.Contains(string(out), "name: block-cloud-metadata") || strings.Contains(string(out), "LoadBalancer") {
		t.Fatal("unapproved metadata helper or public load balancer")
	}
}
