package connectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	confluence "github.com/ctreminiom/go-atlassian/v2/confluence/v2"
	"github.com/ctreminiom/go-atlassian/v2/pkg/infra/models"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

const (
	confluenceCurrent = "current"
	htmlFormat        = "html"
	docxFormat        = "docx"
	pdfFormat         = "pdf"
	markdownFormat    = "md"
)

// ConfluenceConfig binds a Cloud v2 space to provider-managed effective group identities.
// Each group account must have exactly that source group's permissions, with no
// additional memberships, individual grants, admin key or impersonation privileges.
type ConfluenceConfig struct {
	Endpoint, SpaceID, Tenant, KnowledgeBase string
	Reader                                   Credential
	Groups                                   map[string]Credential
}

// Confluence uses the MIT go-atlassian loader without parsing documents outside
// the isolated parser. Only current pages in the configured space are eligible.
type Confluence struct {
	config    ConfluenceConfig
	reader    *confluence.Client
	groups    map[string]*confluence.Client
	transport *http.Transport
}

type sourceReadTransport struct {
	host string
	base http.RoundTripper
}

func (t sourceReadTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodGet || request.URL.Scheme != secureScheme || request.URL.Host != t.host || request.URL.User != nil || !strings.HasPrefix(request.URL.Path, "/wiki/api/v2/pages") || request.Header.Get("Atl-Confluence-With-Admin-Key") != "" {
		return nil, ErrSourceUnavailable
	}
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, ErrSourceUnavailable
	}
	// Bound the SDK's io.ReadAll before it can allocate an unbounded response.
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxSourceBytes+1))
	_ = response.Body.Close()
	if err != nil || len(data) > MaxSourceBytes {
		return nil, ErrSourceUnavailable
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

// NewConfluence creates bounded, read-only clients; credentials never reach parser pods.
func NewConfluence(config ConfluenceConfig, transport *http.Transport) (*Confluence, error) {
	location, err := url.Parse(config.Endpoint)
	if err != nil || location.Scheme != secureScheme || location.Host == "" || location.User != nil || location.Path != "" || location.RawQuery != "" || location.Fragment != "" || !confluenceNumber(config.SpaceID) || config.Tenant == "" || config.KnowledgeBase == "" || len(config.Groups) == 0 || len(config.Groups) > 128 {
		return nil, ErrSourceUnavailable
	}
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, ErrSourceUnavailable
		}
		transport = base.Clone()
	} else {
		transport = transport.Clone()
	}
	if transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify {
		return nil, ErrSourceUnavailable
	}
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 15 * time.Second
	makeClient := func(credential Credential) (*confluence.Client, error) {
		if credential.AccessKey == "" || credential.SecretKey == "" || credential.SessionToken != "" || len(credential.AccessKey) > 512 || len(credential.SecretKey) > 8192 || strings.ContainsAny(credential.AccessKey, ":\x00\r\n") || strings.ContainsAny(credential.SecretKey, "\x00\r\n") {
			return nil, ErrSourceUnavailable
		}
		client, e := confluence.New(&http.Client{Transport: sourceReadTransport{host: location.Host, base: transport}, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, config.Endpoint)
		if e != nil {
			return nil, ErrSourceUnavailable
		}
		client.Auth.SetBasicAuth(credential.AccessKey, credential.SecretKey)
		return client, nil
	}
	reader, err := makeClient(config.Reader)
	if err != nil {
		return nil, err
	}
	source := &Confluence{config: config, reader: reader, groups: map[string]*confluence.Client{}, transport: transport}
	identities := map[string]bool{config.Reader.AccessKey: true}
	for group, credential := range config.Groups {
		if !strings.HasPrefix(group, "/") || len(group) > 512 || strings.ContainsAny(group, "\x00\r\n") || identities[credential.AccessKey] {
			return nil, ErrSourceUnavailable
		}
		client, e := makeClient(credential)
		if e != nil {
			return nil, e
		}
		source.groups[group] = client
		identities[credential.AccessKey] = true
	}
	source.config.Reader = Credential{}
	source.config.Groups = nil
	return source, nil
}

func confluenceNumber(value string) bool {
	number, err := strconv.Atoi(value)
	return err == nil && number > 0 && strconv.Itoa(number) == value
}

func confluenceKey(value string) string {
	if !confluenceNumber(value) {
		return ""
	}
	return strings.Repeat("0", 20-len(value)) + value
}

func confluenceID(key string) (int, error) {
	id, err := strconv.Atoi(key)
	if err != nil || id < 1 || len(key) != 20 || confluenceKey(strconv.Itoa(id)) != key {
		return 0, ErrSourceChanged
	}
	return id, nil
}

func (c *Confluence) page(ctx context.Context, client *confluence.Client, key, revision, format string) (*models.PageScheme, error) {
	id, err := confluenceID(key)
	if err != nil || !confluenceNumber(revision) {
		return nil, ErrSourceChanged
	}
	page, response, err := client.Page.Get(ctx, id, format, false, 0)
	if err != nil {
		if response != nil && (response.Code == http.StatusForbidden || response.Code == http.StatusNotFound) {
			return nil, ErrSourceChanged
		}
		return nil, ErrSourceUnavailable
	}
	if response == nil || response.Code != http.StatusOK || page == nil || page.ID != strconv.Itoa(id) || page.SpaceID != c.config.SpaceID || page.Status != confluenceCurrent || page.Version == nil || strconv.Itoa(page.Version.Number) != revision {
		return nil, ErrSourceChanged
	}
	return page, nil
}

// Authorize probes real source view access, including inherited restrictions, as
// every mapped group identity. API errors cannot renew a cached or partial grant.
func (c *Confluence) Authorize(ctx context.Context, key, revision string) (rag.ACL, error) {
	acl := rag.ACL{Tenant: c.config.Tenant, KnowledgeBase: c.config.KnowledgeBase, Document: key, CheckedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := c.page(ctx, c.reader, key, revision, ""); err != nil {
		return acl, err
	}
	names := make([]string, 0, len(c.groups))
	for name := range c.groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		// A group denial is authoritative only for 403/404. Changed metadata and
		// expired authentication are failures of the whole permission snapshot.
		id, _ := confluenceID(key)
		page, response, err := c.groups[name].Page.Get(ctx, id, "", false, 0)
		if response != nil && (response.Code == http.StatusForbidden || response.Code == http.StatusNotFound) {
			continue
		}
		if err != nil || response == nil || response.Code != http.StatusOK || page == nil || page.ID != strconv.Itoa(id) || page.SpaceID != c.config.SpaceID || page.Status != confluenceCurrent || page.Version == nil || strconv.Itoa(page.Version.Number) != revision {
			return acl, ErrSourceUnavailable
		}
		acl.Groups = append(acl.Groups, name)
	}
	if _, err := c.page(ctx, c.reader, key, revision, ""); err != nil {
		return acl, err
	}
	return acl, nil
}

// Fetch obtains raw storage HTML for the exact revision; only the networkless
// Docling stage interprets it. Attachments and remote macros are not fetched.
func (c *Confluence) Fetch(ctx context.Context, key, revision string) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	acl, err := c.Authorize(ctx, key, revision)
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{Revision: revision, Format: htmlFormat, ACL: acl}
	if len(acl.Groups) == 0 {
		return out, nil
	}
	page, err := c.page(ctx, c.reader, key, revision, "storage")
	if err != nil {
		return Snapshot{}, err
	}
	if page.Body == nil || page.Body.Storage == nil || page.Body.Storage.Representation != "storage" || len(page.Body.Storage.Value) == 0 || len(page.Body.Storage.Value) > MaxSourceBytes {
		return Snapshot{}, ErrSourceUnavailable
	}
	if _, err := c.page(ctx, c.reader, key, revision, ""); err != nil {
		return Snapshot{}, err
	}
	out.Bytes = []byte(page.Body.Storage.Value)
	sum := sha256.Sum256(out.Bytes)
	out.SHA256 = hex.EncodeToString(sum[:])
	return out, nil
}

// Close releases connections on provider configuration or credential rotation.
func (c *Confluence) Close() { c.transport.CloseIdleConnections() }
