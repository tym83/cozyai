package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tym83/cozyai/internal/workbench/worker"

	"github.com/tym83/cozyai/internal/workload"
)

func TestLocalResolverRejectsForeignTenantAndCluster(t *testing.T) {
	r := localAppCluster{cluster: &workload.Cluster{Kind: workload.KindAppCluster, TenantNamespace: "tenant-bank"}}
	if _, err := r.Resolve(t.Context(), "tenant-bank"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(t.Context(), "other"); err == nil {
		t.Fatal("foreign tenant accepted")
	}
	r.cluster.Kind = workload.KindComputePlane
	if _, err := r.Resolve(t.Context(), "tenant-bank"); err == nil {
		t.Fatal("compute plane accepted")
	}
}

func TestMigrationReachesDatabaseWithoutKubernetesCredentials(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	dir := t.TempDir()
	c := worker.Config{Tenant: "tenant-bank", Namespace: "tenant-bank", KnowledgeUID: "kb-uid", KnowledgeName: "policies", AISystem: "assistant", Collection: "kb_collection", GatewayURL: "https://gateway.example/v1", QdrantURL: "https://qdrant.example", AuditURL: "https://audit.example", EmbeddingModel: "embedding", Dimensions: 2, ChunkCharacters: 1024, SyncSeconds: 300, ParserImage: "example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "sandbox", EncryptedStorageClass: "encrypted", Sources: []worker.Source{{Name: "policies", Kind: "s3", Endpoint: "https://s3.example", Region: "region", Bucket: "bucket", Groups: []string{"/bank/risk"}}}}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately invalid database settings stop before network I/O. Reaching
	// database validation proves migration does not load Kubernetes credentials
	// or require any source, gateway, Qdrant or audit Secret.
	for name, body := range map[string][]byte{"config.json": data, "database-dsn": []byte("invalid"), "ca.crt": []byte("invalid")} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err = run([]string{"--migrate", "--config=" + filepath.Join(dir, "config.json"), "--credentials=" + dir})
	if err == nil || !strings.Contains(err.Error(), "open database") {
		t.Fatalf("migration did not reach database validation: %v", err)
	}
}
