package serverless

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// S3 is a path-style, Signature V4 S3 blob adapter. Credentials are supplied
// by a Kubernetes Secret; requests never use client-supplied storage settings.
// Bucket lifecycle must reclaim unreferenced objects after interrupted writes.
type S3 struct {
	Endpoint, Bucket, Region, AccessKey, SecretKey, SessionToken string
	Client                                                       *http.Client
}

func (s *S3) request(ctx context.Context, method, key string, body []byte) ([]byte, error) {
	base, e := url.Parse(s.Endpoint)
	if e != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" {
		return nil, fmt.Errorf("S3 endpoint must be HTTPS")
	}
	if strings.Contains(key, "..") || strings.HasPrefix(key, "/") {
		return nil, fmt.Errorf("invalid blob key")
	}
	base.Path = strings.TrimSuffix(base.Path, "/") + "/" + s.Bucket + "/" + key
	r, e := http.NewRequestWithContext(ctx, method, base.String(), bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	now := time.Now().UTC()
	date := now.Format("20060102")
	stamp := now.Format("20060102T150405Z")
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", payload)
	headers := "host:" + r.URL.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\n"
	signed := "host;x-amz-content-sha256;x-amz-date"
	if s.SessionToken != "" {
		r.Header.Set("X-Amz-Security-Token", s.SessionToken)
		headers += "x-amz-security-token:" + s.SessionToken + "\n"
		signed += ";x-amz-security-token"
	}
	canonical := method + "\n" + r.URL.EscapedPath() + "\n\n" + headers + "\n" + signed + "\n" + payload
	hash := sha256.Sum256([]byte(canonical))
	scope := date + "/" + s.Region + "/s3/aws4_request"
	signing := Digest(Digest(Digest(Digest([]byte("AWS4"+s.SecretKey), date), s.Region), "s3"), "aws4_request")
	signature := hex.EncodeToString(Digest(signing, "AWS4-HMAC-SHA256\n"+stamp+"\n"+scope+"\n"+hex.EncodeToString(hash[:])))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, e := client.Do(r)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return nil, fmt.Errorf("S3 %s returned %d", method, res.StatusCode)
	}
	data, e := io.ReadAll(io.LimitReader(res.Body, (20<<20)+1))
	if len(data) > 20<<20 {
		return nil, fmt.Errorf("S3 object exceeds limit")
	}
	return data, e
}
func (s *S3) Put(c context.Context, k string, b []byte) error {
	_, e := s.request(c, "PUT", k, b)
	return e
}
func (s *S3) Get(c context.Context, k string) ([]byte, error) { return s.request(c, "GET", k, nil) }
func (s *S3) Delete(c context.Context, k string) error {
	_, e := s.request(c, "DELETE", k, nil)
	return e
}
