package worker

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureConfig() Config {
	return Config{Tenant: "tenant-bank", Namespace: "tenant-bank", KnowledgeUID: "kb-uid", KnowledgeName: "policies", AISystem: "assistant", Collection: "kb_collection", GatewayURL: "https://gateway.example/v1", QdrantURL: "https://qdrant.example", AuditURL: "https://audit.example", EmbeddingModel: "embedding", Dimensions: 2, ChunkCharacters: 1024, SyncSeconds: 300, ParserImage: "example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "sandbox", EncryptedStorageClass: "encrypted", Sources: []Source{{Name: "policies", Kind: "s3", Endpoint: "https://s3.example", Region: "region", Bucket: "bucket", Groups: []string{"/bank/risk"}}}}
}

func configJSON(t *testing.T, c Config) []byte {
	t.Helper()
	b, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func TestConfigValidation(t *testing.T) {
	if _, e := Decode(configJSON(t, fixtureConfig())); e != nil {
		t.Fatal(e)
	}
	upload := fixtureConfig()
	upload.Sources[0].Kind = "upload"
	if _, e := Decode(configJSON(t, upload)); e != nil {
		t.Fatal("upload landing source rejected", e)
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.Namespace = "other" }, func(c *Config) { c.ParserImage = "parser:latest" }, func(c *Config) { c.SyncSeconds = 901 }, func(c *Config) { c.GatewayURL = "http://gateway" }, func(c *Config) { c.QdrantURL = "https://user:password@qdrant" }, func(c *Config) { c.Sources[0].Name = "../escape" }, func(c *Config) { c.Sources[0].Kind = "confluence" }, func(c *Config) { c.Sources[0].Groups = []string{"risk"} }, func(c *Config) { c.Sources = append(c.Sources, c.Sources[0]) }, func(c *Config) { c.AISystem = "" },
	} {
		c := fixtureConfig()
		change(&c)
		if _, e := Decode(configJSON(t, c)); e == nil {
			t.Fatal("unsafe config accepted")
		}
	}
	for _, b := range [][]byte{[]byte(`{"unknown":true}`), append(configJSON(t, fixtureConfig()), []byte(` {}`)...), []byte(strings.Repeat("x", (1<<20)+1))} {
		if _, e := Decode(b); e == nil {
			t.Fatal("malformed config accepted")
		}
	}
}

func TestConfluenceConfig(t *testing.T) {
	for _, value := range []string{"7", "", "07", "-1", "1/path", "9223372036854775808"} {
		c := fixtureConfig()
		c.Sources[0] = Source{Name: "policies", Kind: "confluence", Endpoint: "https://wiki.example", SpaceID: value, Groups: []string{"/bank/risk"}}
		_, err := Decode(configJSON(t, c))
		if (err == nil) != (value == "7") {
			t.Fatal("invalid space validation", value, err)
		}
	}
}

func TestProjectedCredentialRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	write := func(name string, b []byte) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(dir, name), b, 0o600); e != nil {
			t.Fatal(e)
		}
	}
	write("config.json", configJSON(t, fixtureConfig()))
	for _, name := range []string{"database-dsn", "gateway-token", "qdrant-key", "audit-token", "ca.crt", "tls.crt", "tls.key", "source-policies.json"} {
		write(name, []byte("private-value"))
	}
	first, e := Load(path, dir)
	if e != nil {
		t.Fatal(e)
	}
	second, e := Load(path, dir)
	if e != nil || second.Revision != first.Revision {
		t.Fatal("unstable projection", e)
	}
	write("gateway-token", []byte("rotated-private-value"))
	rotated, e := Load(path, dir)
	if e != nil || rotated.Revision == first.Revision {
		t.Fatal("rotation not fenced", e)
	}
	c := fixtureConfig()
	c.Suspended = true
	write("config.json", configJSON(t, c))
	if _, e = Load(path, dir); e == nil {
		t.Fatal("suspended knowledge loaded")
	}
	write("config.json", configJSON(t, fixtureConfig()))
	if e = os.Remove(filepath.Join(dir, "audit-token")); e != nil {
		t.Fatal(e)
	}
	if _, e = Load(path, dir); e == nil {
		t.Fatal("missing credential accepted")
	}
}

func TestSourceSecretCannotGrantUnprojectedGroups(t *testing.T) {
	s := Snapshot{Config: fixtureConfig(), Secrets: map[string][]byte{"source-policies.json": []byte(`{"reader":{"AccessKey":"reader","SecretKey":"secret"},"groups":{"/bank/risk":{"AccessKey":"risk","SecretKey":"secret"}}}`)}}
	transport := &http.Transport{}
	if _, e := s.sources(transport); e != nil {
		t.Fatal(e)
	}
	s.Config.Sources[0].Groups = []string{"/bank/admin"}
	if _, e := s.sources(transport); e == nil {
		t.Fatal("unprojected group identity accepted")
	}
}

func TestDatabaseTLSNeverFallsBack(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	cfg, e := DatabaseConfig([]byte("postgres://user:password@database.example/workbench?sslmode=verify-full"), ca)
	if e != nil || cfg.ConnConfig.TLSConfig == nil || cfg.ConnConfig.TLSConfig.InsecureSkipVerify {
		t.Fatal("verified TLS rejected", e)
	}
	for _, dsn := range []string{"postgres://user:password@database.example/workbench", "postgres://db/workbench?sslmode=prefer", "postgres://db/workbench?sslmode=require", "postgres://db/workbench?sslmode=disable", "postgres://db/workbench?sslmode=verify-ca", "host=/tmp dbname=workbench", "postgres://db/?sslmode=verify-full", "postgres://db/workbench?sslmode=verify-full&sslmode=disable"} {
		if _, e = DatabaseConfig([]byte(dsn), ca); e == nil {
			t.Fatal("unsafe database configuration accepted")
		}
	}
	if _, e = DatabaseConfig([]byte("postgres://db/workbench?sslmode=verify-full"), []byte("bad CA")); e == nil {
		t.Fatal("bad trust accepted")
	}
}

func TestMigrationCredentialsAreMinimal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	for name, data := range map[string][]byte{"config.json": configJSON(t, fixtureConfig()), "database-dsn": []byte("private database URL"), "ca.crt": []byte("database trust")} {
		if e := os.WriteFile(filepath.Join(dir, name), data, 0o600); e != nil {
			t.Fatal(e)
		}
	}
	s, e := LoadMigration(path, dir)
	if e != nil || len(s.Secrets) != 2 {
		t.Fatal("migration requested unrelated credentials", e)
	}
	if _, e = Load(path, dir); e == nil {
		t.Fatal("runtime accepted missing credentials")
	}
}

func TestSharePointLibraryConfig(t *testing.T) {
	for _, id := range []string{"00000000-0000-4000-8000-000000000003", "", "../library", "{00000000-0000-4000-8000-000000000003}"} {
		c := fixtureConfig()
		c.Sources[0] = Source{Name: "policies", Kind: "sharepoint", Endpoint: "https://sharepoint.example/sites/fixture", ListID: id, Groups: []string{"/bank/risk"}}
		_, err := Decode(configJSON(t, c))
		if (err == nil) != (id == "00000000-0000-4000-8000-000000000003") {
			t.Fatal("invalid library validation", err)
		}
	}
}
