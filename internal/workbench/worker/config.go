// Package worker loads provider-projected ingestion settings. Configuration is
// Kubernetes-owned; credentials and document content are never persisted here.
package worker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Source declares a provider-approved ingestion source and group mapping.
type Source struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Endpoint string   `json:"endpoint"`
	Region   string   `json:"region"`
	Bucket   string   `json:"bucket"`
	Prefix   string   `json:"prefix"`
	SpaceID  string   `json:"spaceID,omitempty"`
	ListID   string   `json:"listID,omitempty"`
	Groups   []string `json:"groups"`
}

// Config contains projected Kubernetes settings for one knowledge worker.
type Config struct {
	ParserBroker          bool     `json:"parserBroker"`
	Tenant                string   `json:"tenant"`
	KnowledgeUID          string   `json:"knowledgeUID"`
	KnowledgeName         string   `json:"knowledgeName"`
	AISystem              string   `json:"aiSystem"`
	Namespace             string   `json:"namespace"`
	Collection            string   `json:"collection"`
	GatewayURL            string   `json:"gatewayURL"`
	QdrantURL             string   `json:"qdrantURL"`
	AuditURL              string   `json:"auditURL"`
	EmbeddingModel        string   `json:"embeddingModel"`
	Dimensions            int      `json:"dimensions"`
	ChunkCharacters       int      `json:"chunkCharacters"`
	SyncSeconds           int      `json:"syncSeconds"`
	ParserImage           string   `json:"parserImage"`
	RuntimeClass          string   `json:"runtimeClass"`
	EncryptedStorageClass string   `json:"encryptedStorageClass"`
	Suspended             bool     `json:"suspended"`
	Sources               []Source `json:"sources"`
}

var (
	// ErrConfig is a content-free runtime configuration failure.
	ErrConfig  = errors.New("invalid ingestion runtime configuration")
	pinned     = regexp.MustCompile(`^[^\s@]+@sha256:[a-f0-9]{64}$`)
	collection = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

// Decode strictly validates a projected ingestion configuration.
func Decode(data []byte) (Config, error) {
	var c Config
	if err := decodeStrict(data, &c); err != nil {
		return c, ErrConfig
	}
	if len(validation.IsDNS1123Label(c.Tenant)) != 0 || c.Namespace != c.Tenant || len(validation.IsDNS1123Subdomain(c.KnowledgeName)) != 0 || c.KnowledgeUID == "" || len(c.KnowledgeUID) > 128 || c.AISystem == "" || c.EmbeddingModel == "" || !collection.MatchString(c.Collection) || c.Dimensions < 1 || c.Dimensions > 65536 || c.ChunkCharacters < 128 || c.ChunkCharacters > 8192 || c.SyncSeconds < 30 || c.SyncSeconds > 600 || !pinned.MatchString(c.ParserImage) || len(validation.IsDNS1123Subdomain(c.RuntimeClass)) != 0 || len(validation.IsDNS1123Subdomain(c.EncryptedStorageClass)) != 0 || len(c.Sources) < 1 || len(c.Sources) > 64 {
		return c, ErrConfig
	}
	for _, raw := range []string{c.GatewayURL, c.QdrantURL, c.AuditURL} {
		if !https(raw) {
			return c, ErrConfig
		}
	}
	seen := map[string]bool{}
	for _, s := range c.Sources {
		if len(validation.IsDNS1123Label(s.Name)) != 0 || seen[s.Name] || !https(s.Endpoint) || len(s.Groups) == 0 || len(s.Groups) > 128 {
			return c, ErrConfig
		}
		if !validSourceLocation(s) {
			return c, ErrConfig
		}
		seen[s.Name] = true
		groups := map[string]bool{}
		for _, g := range s.Groups {
			if !strings.HasPrefix(g, "/") || groups[g] || strings.ContainsAny(g, "\x00\r\n") {
				return c, ErrConfig
			}
			groups[g] = true
		}
	}
	return c, nil
}

func https(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func decodeStrict(b []byte, out any) error {
	if len(b) == 0 || len(b) > 1<<20 {
		return ErrConfig
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil {
		return ErrConfig
	}
	var extra any
	if !errors.Is(d.Decode(&extra), io.EOF) {
		return ErrConfig
	}
	return nil
}

// ReadFile permits Kubernetes projected-volume symlinks. Paths must be supplied
// by the trusted executable; source URLs and documents cannot choose file paths.
func ReadFile(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrConfig
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() {
		return nil, ErrConfig
	}
	b, e := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if e != nil || len(b) == 0 || len(b) > 1<<20 {
		return nil, ErrConfig
	}
	return b, nil
}

// Snapshot binds configuration and credential bytes to an opaque revision.
type Snapshot struct {
	Config   Config
	Revision string
	Secrets  map[string][]byte
}

// Load reads the config twice to detect a projected ConfigMap revision changing
// during loading. Credential bytes participate in the opaque revision so secret
// rotation invalidates in-flight bindings; they never enter queue/audit state.
func Load(path, credentials string) (Snapshot, error) {
	var out Snapshot
	b, e := ReadFile(path)
	if e != nil {
		return out, ErrConfig
	}
	c, e := Decode(b)
	if e != nil || c.Suspended {
		return out, ErrConfig
	}
	names := []string{"database-dsn", "gateway-token", "qdrant-key", "audit-token", "ca.crt", "tls.crt", "tls.key"}
	for _, s := range c.Sources {
		names = append(names, "source-"+s.Name+".json")
	}
	values := map[string][]byte{}
	h := sha256.New()
	h.Write(b)
	for _, name := range names {
		data, e := ReadFile(filepath.Join(credentials, name))
		if e != nil {
			return out, ErrConfig
		}
		values[name] = data
		h.Write([]byte{0})
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(data)
	}
	again, e := ReadFile(path)
	if e != nil || !bytes.Equal(b, again) {
		return out, ErrConfig
	}
	return Snapshot{Config: c, Revision: hex.EncodeToString(h.Sum(nil)), Secrets: values}, nil
}

// LoadMigration needs only database authentication and trust, never source,
// gateway, index-writer or audit credentials.
func LoadMigration(path, credentials string) (Snapshot, error) {
	var out Snapshot
	data, e := ReadFile(path)
	if e != nil {
		return out, e
	}
	c, e := Decode(data)
	if e != nil || c.Suspended {
		return out, ErrConfig
	}
	secrets := map[string][]byte{}
	for _, name := range []string{"database-dsn", "ca.crt"} {
		b, e := ReadFile(filepath.Join(credentials, name))
		if e != nil {
			return out, e
		}
		secrets[name] = b
	}
	return Snapshot{Config: c, Secrets: secrets}, nil
}

func validSourceLocation(s Source) bool {
	switch s.Kind {
	case "s3", "upload":
		return s.Region != "" && s.Bucket != "" && s.SpaceID == "" && s.ListID == ""
	case "confluence":
		id, err := strconv.ParseInt(s.SpaceID, 10, 64)
		endpoint, e := url.Parse(s.Endpoint)
		return err == nil && e == nil && id > 0 && strconv.FormatInt(id, 10) == s.SpaceID && endpoint.Path == "" && s.Region == "" && s.Bucket == "" && s.Prefix == "" && s.ListID == ""
	case "sharepoint":
		id, err := uuid.Parse(s.ListID)
		return err == nil && id.String() == s.ListID && s.SpaceID == "" && s.Region == "" && s.Bucket == "" && s.Prefix == ""
	default:
		return false
	}
}
