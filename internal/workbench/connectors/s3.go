// Package connectors reads source content and authoritative permissions separately
// from isolated parsing. Source credentials never cross the parsing boundary.
package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

// MaxSourceBytes bounds a source document before isolated parsing.
const MaxSourceBytes = 16 << 20

const (
	secureScheme = "https"
	nullVersion  = "null"
)

var (
	// ErrSourceChanged indicates that an immutable source revision is no longer current.
	ErrSourceChanged = errors.New("source version changed")
	// ErrSourceUnavailable indicates that authoritative source access could not be established.
	ErrSourceUnavailable = errors.New("source unavailable")
)

// Credential is projected from workload-local Secrets, never request JSON.
type (
	Credential struct{ AccessKey, SecretKey, SessionToken string }
	// S3Config binds a source scope to provider-approved group identities.
	S3Config struct {
		Endpoint, Region, Bucket, Prefix, Tenant, KnowledgeBase string
		Reader                                                  Credential
		// Each identity must represent the corresponding Keycloak group's effective
		// S3/KMS access. The provider owns this mapping, not the document uploader.
		Groups map[string]Credential
	}
)

// S3 reads immutable object versions and probes effective source permissions.
type S3 struct {
	config    S3Config
	reader    *minio.Client
	groups    map[string]*minio.Client
	transport *http.Transport
}

// Snapshot contains verified source bytes and independently derived permissions.
type Snapshot struct {
	Revision, SHA256, Format string
	Bytes                    []byte
	ACL                      rag.ACL
}
type destinationTransport struct {
	host string
	base http.RoundTripper
}

func (t destinationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != secureScheme || r.URL.Host != t.host {
		return nil, ErrSourceUnavailable
	}
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return response, fmt.Errorf("S3 source transport: %w", err)
	}
	return response, nil
}

// NewS3 uses an Apache-2.0 S3 client already used by the platform; it does not
// deploy or require the excluded MinIO server. Transport must verify server TLS.
func NewS3(c S3Config, transport *http.Transport) (*S3, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != secureScheme || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.Region == "" || c.Bucket == "" || c.Tenant == "" || c.KnowledgeBase == "" || len(c.Groups) == 0 || len(c.Groups) > 128 || strings.HasPrefix(c.Prefix, "/") {
		return nil, errors.New("invalid S3 source configuration")
	}
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("default HTTP transport unavailable")
		}
		transport = base.Clone()
	} else {
		transport = transport.Clone()
	}
	if transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify {
		return nil, errors.New("S3 TLS verification is required")
	}
	transport.Proxy = nil
	rt := destinationTransport{host: u.Host, base: transport}
	makeClient := func(cred Credential) (*minio.Client, error) {
		if cred.AccessKey == "" || cred.SecretKey == "" || strings.ContainsAny(cred.AccessKey+cred.SecretKey+cred.SessionToken, "\r\n") {
			return nil, errors.New("invalid source credential")
		}
		return minio.New(u.Host, &minio.Options{Secure: true, Region: c.Region, Creds: credentials.NewStaticV4(cred.AccessKey, cred.SecretKey, cred.SessionToken), Transport: rt, BucketLookup: minio.BucketLookupPath})
	}
	reader, err := makeClient(c.Reader)
	if err != nil {
		return nil, err
	}
	s := &S3{transport: transport, config: c, reader: reader, groups: map[string]*minio.Client{}}
	for group, cred := range c.Groups {
		if group == "" || len(group) > 512 || cred.AccessKey == c.Reader.AccessKey {
			return nil, errors.New("source groups require separate scoped identities")
		}
		cl, e := makeClient(cred)
		if e != nil {
			return nil, e
		}
		s.groups[group] = cl
	}
	// Do not retain a second credential copy in configuration used for routing.
	s.config.Reader = Credential{}
	s.config.Groups = nil
	return s, nil
}

func (s *S3) object(key string) bool {
	return key != "" && len(key) <= 1024 && strings.HasPrefix(key, s.config.Prefix) && !strings.ContainsAny(key, "\x00\r\n")
}

func versionMatches(info minio.ObjectInfo, revision string) bool {
	return revision != "" && revision != nullVersion && info.VersionID == revision && !info.IsDeleteMarker
}

// Authorize probes actual versioned reads, including KMS decrypt authorization,
// as each mapped group identity. Object tags and metadata never grant access.
// Transient/source errors abort the whole snapshot, rather than renewing a
// partially cached grant. CheckedAt precedes all probes, bounding their lifetime.
func (s *S3) Authorize(ctx context.Context, key, revision string) (rag.ACL, error) {
	acl := rag.ACL{Tenant: s.config.Tenant, KnowledgeBase: s.config.KnowledgeBase, Document: key, CheckedAt: time.Now().UTC()}
	if !s.object(key) || revision == "" || revision == nullVersion {
		return acl, ErrSourceChanged
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	current, err := s.reader.StatObject(ctx, s.config.Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return acl, ErrSourceUnavailable
	}
	if !versionMatches(current, revision) {
		return acl, ErrSourceChanged
	}
	if current.Size == 0 {
		return acl, nil
	}
	names := make([]string, 0, len(s.groups))
	for g := range s.groups {
		names = append(names, g)
	}
	sort.Strings(names)
	for _, group := range names {
		allowed, e := s.probeGroup(ctx, s.groups[group], key, revision)
		if e != nil {
			return acl, e
		}
		if allowed {
			acl.Groups = append(acl.Groups, group)
		}
	}
	current, err = s.reader.StatObject(ctx, s.config.Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return acl, ErrSourceUnavailable
	}
	if !versionMatches(current, revision) {
		return acl, ErrSourceChanged
	}
	return acl, nil
}

// Fetch reads only immutable object versions and checks the current source
// again after download. Call Authorize again after parsing before index writes.
func (s *S3) Fetch(ctx context.Context, key, revision string) (Snapshot, error) {
	var out Snapshot
	if !s.object(key) {
		return out, ErrSourceUnavailable
	}
	format := strings.TrimPrefix(strings.ToLower(path.Ext(key)), ".")
	switch format {
	case pdfFormat, docxFormat, htmlFormat, markdownFormat:
	default:
		return out, errors.New("unsupported source format")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	acl, err := s.Authorize(ctx, key, revision)
	if err != nil {
		return out, err
	}
	out = Snapshot{Revision: revision, Format: format, ACL: acl}
	// An explicit empty grant is a revocation; never parse or embed its content.
	if len(acl.Groups) == 0 {
		return out, nil
	}
	obj, err := s.reader.GetObject(ctx, s.config.Bucket, key, minio.GetObjectOptions{VersionID: revision})
	if err != nil {
		return Snapshot{}, ErrSourceUnavailable
	}
	defer obj.Close()
	info, err := obj.Stat()
	if err != nil || !versionMatches(info, revision) || info.Size < 1 || info.Size > MaxSourceBytes {
		return Snapshot{}, ErrSourceUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(obj, MaxSourceBytes+1))
	if err != nil || int64(len(data)) != info.Size || len(data) > MaxSourceBytes {
		return Snapshot{}, ErrSourceUnavailable
	}
	current, err := s.reader.StatObject(ctx, s.config.Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return Snapshot{}, ErrSourceUnavailable
	}
	if !versionMatches(current, revision) {
		return Snapshot{}, ErrSourceChanged
	}
	sum := sha256.Sum256(data)
	out.SHA256 = hex.EncodeToString(sum[:])
	out.Bytes = data
	return out, nil
}

// Reference identifies a source-local object and its immutable revision.
type Reference struct{ Key, Revision string }

// Discover returns a bounded lexical page. Persist next only after every returned
// reference is enqueued. A final empty next marks a complete inventory pass;
// incomplete/failed passes must never be interpreted as source deletions.
func (s *S3) Discover(ctx context.Context, after string, limit int) (refs []Reference, next string, err error) {
	if limit < 1 || limit > 1000 || after != "" && !s.object(after) {
		return nil, "", errors.New("invalid source discovery cursor")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	seen := 0
	previous := after
	for item := range s.reader.ListObjects(ctx, s.config.Bucket, minio.ListObjectsOptions{Prefix: s.config.Prefix, StartAfter: after, Recursive: true, MaxKeys: limit}) {
		if item.Err != nil || !s.object(item.Key) || item.Key <= previous {
			return nil, "", ErrSourceUnavailable
		}
		previous = item.Key
		seen++
		ref, include, e := s.reference(ctx, item.Key)
		if e != nil {
			return nil, "", e
		}
		if include {
			refs = append(refs, ref)
		}
		if seen >= limit {
			return refs, item.Key, nil
		}
	}
	if ctx.Err() != nil {
		return nil, "", ErrSourceUnavailable
	}
	return refs, "", nil
}

// Close releases idle source connections when a credential/configuration snapshot ends.
func (s *S3) Close() {
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
}

func (s *S3) probeGroup(ctx context.Context, cl *minio.Client, key, revision string) (bool, error) {
	opts := minio.GetObjectOptions{VersionID: revision}
	if opts.SetRange(0, 0) != nil {
		return false, ErrSourceUnavailable
	}
	obj, e := cl.GetObject(ctx, s.config.Bucket, key, opts)
	if e != nil {
		return sourceProbeError(e)
	}
	defer obj.Close()
	var b [1]byte
	if _, e = io.ReadFull(obj, b[:]); e != nil {
		return sourceProbeError(e)
	}
	info, e := obj.Stat()
	if e != nil {
		return sourceProbeError(e)
	}
	if !versionMatches(info, revision) {
		return false, ErrSourceUnavailable
	}
	return true, nil
}

func sourceProbeError(err error) (bool, error) {
	switch minio.ToErrorResponse(err).Code {
	case "AccessDenied", "NoSuchKey", "NoSuchVersion":
		return false, nil
	default:
		return false, ErrSourceUnavailable
	}
}

func (s *S3) reference(ctx context.Context, key string) (Reference, bool, error) {
	switch strings.ToLower(path.Ext(key)) {
	case ".pdf", ".docx", ".html", ".md":
	default:
		return Reference{}, false, nil
	}
	info, e := s.reader.StatObject(ctx, s.config.Bucket, key, minio.StatObjectOptions{})
	if e != nil {
		if minio.ToErrorResponse(e).Code == "NoSuchKey" {
			return Reference{}, false, nil
		}
		return Reference{}, false, ErrSourceUnavailable
	}
	if !versionMatches(info, info.VersionID) {
		return Reference{}, false, ErrSourceChanged
	}
	return Reference{Key: key, Revision: info.VersionID}, true, nil
}
