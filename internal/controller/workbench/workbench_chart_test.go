package workbench

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	foundQdrant := false
	for document := range strings.SplitSeq(rendered, "\n---") {
		if !strings.Contains(document, "kind: StatefulSet\n") {
			continue
		}
		var statefulSet appsv1.StatefulSet
		if err := yaml.Unmarshal([]byte(document), &statefulSet); err != nil {
			t.Fatal(err)
		}
		if statefulSet.Name != "bank-qdrant" {
			continue
		}
		foundQdrant = true
		containers := statefulSet.Spec.Template.Spec.Containers
		if len(containers) != 2 || containers[1].Name != "qdrant-health" {
			t.Fatal("local authenticated readiness container missing")
		}
		health := containers[1]
		storagePaths := map[string]string{}
		for _, variable := range containers[0].Env {
			storagePaths[variable.Name] = variable.Value
		}
		if storagePaths["QDRANT__STORAGE__SNAPSHOTS_PATH"] != "/qdrant/storage/snapshots" ||
			storagePaths["QDRANT__STORAGE__TEMP_PATH"] != "/qdrant/storage/snapshots_temp" {
			t.Fatal("snapshot content must stay on the encrypted data PVC")
		}
		dataMounted := false
		for _, mount := range containers[0].VolumeMounts {
			if mount.Name == "data" && mount.MountPath == "/qdrant/storage" && mount.SubPath == "" {
				dataMounted = true
			}
			if strings.HasPrefix(mount.MountPath, "/qdrant/storage/") || mount.MountPath == "/qdrant/snapshots" {
				t.Fatal("a separate mount bypasses snapshot PVC storage")
			}
		}
		if !dataMounted || len(statefulSet.Spec.VolumeClaimTemplates) != 1 ||
			statefulSet.Spec.VolumeClaimTemplates[0].Name != "data" ||
			statefulSet.Spec.VolumeClaimTemplates[0].Spec.StorageClassName == nil ||
			*statefulSet.Spec.VolumeClaimTemplates[0].Spec.StorageClassName == "" {
			t.Fatal("persistent snapshot storage missing")
		}
		for _, volume := range statefulSet.Spec.Template.Spec.Volumes {
			if volume.EmptyDir != nil && volume.EmptyDir.Medium != corev1.StorageMediumMemory {
				t.Fatal("Qdrant must not spill temporary content to node disk")
			}
		}
		if health.ReadinessProbe == nil || health.ReadinessProbe.Exec == nil ||
			strings.Join(health.ReadinessProbe.Exec.Command, " ") != "/workbench-qdrant-health" ||
			health.ReadinessProbe.TimeoutSeconds != 3 || health.ReadinessProbe.FailureThreshold != 1 {
			t.Fatal("Qdrant readiness is not bounded and fail closed")
		}
		if len(health.VolumeMounts) != 1 || health.VolumeMounts[0].Name != "health-tls" || !health.VolumeMounts[0].ReadOnly {
			t.Fatal("health container must only mount its own client identity")
		}
		if len(health.Env) != 3 || health.Env[1].Value != "$(POD_NAME).bank-qdrant-headless.tenant-bank.svc" ||
			health.Env[2].ValueFrom.SecretKeyRef.Key != "read-only-api-key" {
			t.Fatal("health container must verify its own peer DNS and use only the reader key")
		}
	}
	if !foundQdrant {
		t.Fatal("Qdrant StatefulSet missing")
	}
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
		assertMLflowMigrationScript(t, rendered, deployment)
		assertMLflowDatabaseRoles(t, deployment)
	}
	if !foundMLflow {
		t.Fatal("MLflow deployment missing")
	}
	for _, required := range []string{"QDRANT__SERVICE__VERIFY_HTTPS_CLIENT_CERTIFICATE", "QDRANT__CLUSTER__P2P__ENABLE_TLS", "read-only-api-key", "whenDeleted: Retain", "pg_try_advisory_lock", "sslmode=verify-full", "127.0.0.1", "automountServiceAccountToken: false"} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("security boundary missing: %s", required)
		}
	}
	for _, override := range []string{"qdrant.replicas=1", "qdrant.image=qdrant:latest", "qdrant.healthImage=health:latest", "qdrant.healthTLSSecret=", "qdrant.healthTLSSecret=qdrant-tls", "mlflow.image=mlflow:latest", "mlflow.s3Endpoint=http://s3.example", "mlflow.replicas=1", "mlflow.migrationConnectionSecret=", "mlflow.migrationConnectionSecret=mlflow-connection"} {
		t.Run(override, func(t *testing.T) {
			args := append(append([]string{}, base...), "--set", override)
			if _, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput(); err == nil {
				t.Fatal("unsafe configuration accepted")
			}
		})
	}
}

func assertMLflowMigrationScript(t *testing.T, rendered string, deployment appsv1.Deployment) {
	t.Helper()
	source, err := os.ReadFile("../../../charts/cozyai-workbench/files/mlflow-migrate.py")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(source)
	name := fmt.Sprintf("bank-mlflow-migrate-%x", digest[:8])
	found := false
	for document := range strings.SplitSeq(rendered, "\n---") {
		if !strings.Contains(document, "kind: ConfigMap\n") {
			continue
		}
		var cm corev1.ConfigMap
		// SplitSeq consumed the document separator's preceding newline; preserve
		// it so YAML block-scalar chomping matches the complete manifest.
		if err := yaml.Unmarshal([]byte(document+"\n"), &cm); err != nil {
			t.Fatal(err)
		}
		if cm.Name == name {
			found = cm.Immutable != nil && *cm.Immutable && cm.Data["mlflow-migrate.py"] == string(source)
		}
	}
	if !found {
		t.Fatal("immutable migration source does not match the tested script")
	}
	init := deployment.Spec.Template.Spec.InitContainers[0]
	if strings.Join(init.Command, " ") != "python /etc/workbench-migration/mlflow-migrate.py" || len(init.Args) != 0 {
		t.Fatal("migration must execute the mounted source file")
	}
	mounted, projected := false, false
	for _, mount := range init.VolumeMounts {
		if mount.Name == "migration" {
			mounted = mount.ReadOnly && mount.MountPath == "/etc/workbench-migration" && mount.SubPath == ""
		}
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Name == "migration" {
			projected = volume.ConfigMap != nil && volume.ConfigMap.Name == name
		}
	}
	if !mounted || !projected {
		t.Fatal("migration source volume is not bound to its digest")
	}
}

func assertMLflowDatabaseRoles(t *testing.T, deployment appsv1.Deployment) {
	t.Helper()
	refs := map[string]string{}
	for _, variable := range deployment.Spec.Template.Spec.InitContainers[0].Env {
		if variable.ValueFrom != nil && variable.ValueFrom.SecretKeyRef != nil {
			refs[variable.Name] = variable.ValueFrom.SecretKeyRef.Name
		}
	}
	if refs["MLFLOW_BACKEND_STORE_URI"] != "mlflow-migration" || refs["MLFLOW_RUNTIME_STORE_URI"] != "mlflow-connection" {
		t.Fatal("migration and runtime database credentials are not separated")
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "mlflow" {
			values := map[string]string{}
			for _, variable := range container.Env {
				if variable.ValueFrom == nil {
					values[variable.Name] = variable.Value
				}
			}
			for _, name := range []string{"MLFLOW_SERVER_ENABLE_JOB_EXECUTION", "MLFLOW_SERVER_JOB_ENABLE_PERIODIC_TASKS", "MLFLOW_SERVER_ENABLE_CUSTOM_SCORERS", "MLFLOW_ENABLE_AI_GATEWAY", "MLFLOW_ENABLE_REMOTE_ASSISTANT"} {
				if values[name] != "false" {
					t.Fatalf("MLflow execution feature %s must be disabled", name)
				}
			}
			if values["HOME"] != "/tmp" || values["TMPDIR"] != "/tmp" || values["PYTHONDONTWRITEBYTECODE"] != "1" {
				t.Fatal("MLflow writable state must use its temporary mount")
			}
		}
		for _, variable := range container.Env {
			if variable.ValueFrom == nil || variable.ValueFrom.SecretKeyRef == nil {
				continue
			}
			if variable.ValueFrom.SecretKeyRef.Name == "mlflow-migration" {
				t.Fatal("server received schema-owner credentials")
			}
			if variable.Name == "MLFLOW_BACKEND_STORE_URI" && variable.ValueFrom.SecretKeyRef.Name != "mlflow-connection" {
				t.Fatal("server database credential changed")
			}
		}
	}
}
