package connectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"
)

// ErrUpload deliberately excludes remote errors, paths and credential material.
// A failed write may have committed: inspect source audit before retrying.
var ErrUpload = errors.New("file upload failed; write outcome may be unknown")

// UploadConfig describes a provider-approved, encrypted landing prefix. The
// caller uses their own scoped source credential, never the ingestion reader.
type UploadConfig struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
	KMSKey   string `json:"kmsKey"`
}

// UploadReceipt identifies source content, not an ACL or an ingestion success.
type UploadReceipt struct {
	Key      string `json:"key"`
	Revision string `json:"revision"`
	SHA256   string `json:"sha256"`
}

type uploadTransport struct {
	host   string
	base   http.RoundTripper
	writes atomic.Int32
}

func (t *uploadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != secureScheme || r.URL.Host != t.host || r.URL.User != nil {
		return nil, ErrUpload
	}
	// Refuse SDK retry/redirect replay of an uncertain write, including 307s.
	if r.Method == http.MethodPut && t.writes.Add(1) != 1 {
		return nil, ErrUpload
	}
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, ErrUpload
	}
	if r.Method == http.MethodPut && response.StatusCode >= 200 && response.StatusCode < 300 && response.Header.Get("X-Amz-Server-Side-Encryption") != "aws:kms" {
		_ = response.Body.Close()
		return nil, ErrUpload
	}
	return response, nil
}

// Upload stores at most 16 MiB under an opaque new key. It requires bucket
// versioning and SSE-KMS, sets no ACL/tags, and never changes bucket configuration.
// The durable ingestion worker discovers the object and checks source permissions
// independently before parsing. Upload never calls the parser or gateway.
func Upload(ctx context.Context, c UploadConfig, credential Credential, format string, data []byte, transport *http.Transport) (UploadReceipt, error) {
	var out UploadReceipt
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != secureScheme || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || c.Region == "" || c.Bucket == "" || c.KMSKey == "" || len(c.Prefix) > 512 || !strings.HasSuffix(c.Prefix, "/") || strings.HasPrefix(c.Prefix, "/") || strings.ContainsAny(c.Prefix, "\x00\r\n") || credential.AccessKey == "" || credential.SecretKey == "" || strings.ContainsAny(credential.AccessKey+credential.SecretKey+credential.SessionToken, "\x00\r\n") || len(data) < 1 || len(data) > MaxSourceBytes {
		return out, ErrUpload
	}
	for segment := range strings.SplitSeq(c.Prefix, "/") {
		if segment == "." || segment == ".." {
			return out, ErrUpload
		}
	}
	switch format {
	case pdfFormat, docxFormat, htmlFormat, markdownFormat:
	default:
		return out, ErrUpload
	}
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return out, ErrUpload
		}
		transport = base.Clone()
	} else {
		transport = transport.Clone()
	}
	if transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify {
		return out, ErrUpload
	}
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 15 * time.Second
	defer transport.CloseIdleConnections()
	client, err := minio.New(u.Host, &minio.Options{Secure: true, Region: c.Region, Creds: credentials.NewStaticV4(credential.AccessKey, credential.SecretKey, credential.SessionToken), Transport: &uploadTransport{host: u.Host, base: transport}, BucketLookup: minio.BucketLookupPath})
	if err != nil {
		return out, ErrUpload
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	versioning, err := client.GetBucketVersioning(ctx, c.Bucket)
	if err != nil || versioning.Status != "Enabled" {
		return out, ErrUpload
	}
	encryption, err := encrypt.NewSSEKMS(c.KMSKey, nil)
	if err != nil {
		return out, ErrUpload
	}
	key := c.Prefix + uuid.NewString() + "." + format
	info, err := client.PutObject(ctx, c.Bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "application/octet-stream", DisableMultipart: true, SendContentMd5: true, ServerSideEncryption: encryption})
	if err != nil || info.VersionID == "" || info.VersionID == nullVersion {
		return out, ErrUpload
	}
	sum := sha256.Sum256(data)
	return UploadReceipt{Key: key, Revision: info.VersionID, SHA256: hex.EncodeToString(sum[:])}, nil
}
