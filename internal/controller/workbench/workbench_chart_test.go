package workbench

import (
	"os/exec"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestOrganizationChartSecurity(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	base := []string{"template", "bank", "../../../charts/cozyai-workbench", "--namespace", "tenant-bank", "-f", "../../../charts/ci/workbench.yaml"}
	out, err := exec.CommandContext(t.Context(), "helm", base...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	rendered := string(out)
	foundMLflow := false
	for document := range strings.SplitSeq(rendered, "\n---") {
		if !strings.Contains(document, "kind: Deployment\n") {
			continue
		}
		var deployment appsv1.Deployment
		if err := yaml.Unmarshal([]byte(document), &deployment); err != nil {
			t.Fatal(err)
		}
		if deployment.Name != "bank-mlflow" {
			continue
		}
		foundMLflow = true
		if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || deployment.Spec.Strategy.RollingUpdate != nil {
			t.Fatal("MLflow schema migration may overlap the previous server version")
		}
		if len(deployment.Spec.Template.Spec.InitContainers) != 1 || deployment.Spec.Template.Spec.InitContainers[0].Name != "migrate-postgres" {
			t.Fatal("MLflow server can start without its migration gate")
		}
	}
	if !foundMLflow {
		t.Fatal("MLflow deployment missing")
	}
	for _, required := range []string{"QDRANT__SERVICE__VERIFY_HTTPS_CLIENT_CERTIFICATE", "QDRANT__CLUSTER__P2P__ENABLE_TLS", "read-only-api-key", "whenDeleted: Retain", "pg_try_advisory_lock", "sslmode=verify-full", "127.0.0.1", "automountServiceAccountToken: false"} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("security boundary missing: %s", required)
		}
	}
	for _, override := range []string{"qdrant.replicas=1", "qdrant.image=qdrant:latest", "mlflow.image=mlflow:latest", "mlflow.s3Endpoint=http://s3.example", "mlflow.replicas=1"} {
		t.Run(override, func(t *testing.T) {
			args := append(append([]string{}, base...), "--set", override)
			if _, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput(); err == nil {
				t.Fatal("unsafe configuration accepted")
			}
		})
	}
}
