package connectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/koltyakov/gosip"
	"github.com/koltyakov/gosip/api"
	"github.com/koltyakov/gosip/auth/anon"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

// SharePointConfig binds a document library and effective delegated group users.
// Provider-managed users must have exactly their mapped group's source rights.
type SharePointConfig struct {
	Endpoint, ListID, Tenant, KnowledgeBase string
	Reader                                  Credential
	Groups                                  map[string]Credential
}

// SharePoint loads library files through the MIT gosip REST client. Application
// tokens are forbidden: probes must execute with source-enforced user permissions.
type SharePoint struct {
	config    SharePointConfig
	endpoint  string
	reader    *gosip.SPClient
	groups    map[string]*gosip.SPClient
	transport *http.Transport
}

type sharePointTransport struct {
	base                            *http.Transport
	origin, prefix, token, identity string
}

// delegatedSharePointToken is only a local shape/expiry guard, not JWT signature
// verification. SharePoint validates the token before any permission decision.
func delegatedSharePointToken(credential Credential) bool {
	if credential.SessionToken != "" || len(credential.SecretKey) > 16384 || strings.ContainsAny(credential.SecretKey, "\x00\r\n") {
		return false
	}
	identity, err := uuid.Parse(credential.AccessKey)
	if err != nil || identity.String() != credential.AccessKey {
		return false
	}
	parts := strings.Split(credential.SecretKey, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		OID     string   `json:"oid"`
		Scope   string   `json:"scp"`
		Roles   []string `json:"roles"`
		Expires int64    `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.OID != credential.AccessKey || len(claims.Roles) != 0 || claims.Expires <= time.Now().Add(time.Minute).Unix() {
		return false
	}
	// This connector requires read-only delegated SharePoint REST consent.
	return claims.Scope == "AllSites.Read"
}

func (t sharePointTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	credential := Credential{AccessKey: t.identity, SecretKey: t.token}
	if !delegatedSharePointToken(credential) || request.Method != http.MethodGet || request.URL.Scheme+"://"+request.URL.Host != t.origin || request.URL.User != nil || !strings.HasPrefix(request.URL.Path, t.prefix) {
		return nil, ErrSourceUnavailable
	}
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+t.token)
	request.Header.Set("X-Gosip-NoRetry", "true")
	request.TransferEncoding = nil
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, ErrSourceUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxSourceBytes+1))
	_ = response.Body.Close()
	if err != nil || len(data) > MaxSourceBytes || (response.StatusCode >= 200 && response.StatusCode < 300 && response.StatusCode != http.StatusOK) {
		return nil, ErrSourceUnavailable
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, nil
}

// NewSharePoint creates origin/library-bound read-only clients with no redirects.
func NewSharePoint(config SharePointConfig, transport *http.Transport) (*SharePoint, error) {
	location, err := url.Parse(config.Endpoint)
	list, e := uuid.Parse(config.ListID)
	if err != nil || e != nil || list.String() != config.ListID || location.Scheme != secureScheme || location.Host == "" || location.User != nil || location.RawQuery != "" || location.Fragment != "" || location.RawPath != "" || (location.Path != "" && strings.TrimSuffix(path.Clean(location.Path), "/") != location.Path) || config.Tenant == "" || config.KnowledgeBase == "" || len(config.Groups) == 0 || len(config.Groups) > 128 {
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
	endpoint := config.Endpoint + "/_api/web/lists(guid'" + config.ListID + "')/items"
	makeClient := func(credential Credential) (*gosip.SPClient, error) {
		if !delegatedSharePointToken(credential) {
			return nil, ErrSourceUnavailable
		}
		return &gosip.SPClient{AuthCnfg: &anon.AuthCnfg{SiteURL: config.Endpoint}, Client: http.Client{Transport: sharePointTransport{base: transport, origin: location.Scheme + "://" + location.Host, prefix: location.Path + "/_api/web/lists(guid'" + config.ListID + "')/items", token: credential.SecretKey, identity: credential.AccessKey}, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
	}
	reader, err := makeClient(config.Reader)
	if err != nil {
		return nil, err
	}
	source := &SharePoint{config: config, endpoint: endpoint, reader: reader, groups: map[string]*gosip.SPClient{}, transport: transport}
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

type sharePointItem struct {
	ID         int `json:"Id"`
	ObjectType int `json:"FileSystemObjectType"`
	File       struct {
		ETag   string `json:"ETag"`
		Name   string `json:"Name"`
		Length string `json:"Length"`
		Exists bool   `json:"Exists"`
	} `json:"File"`
}

func sharePointStatus(err error) int {
	if sourceError, ok := errors.AsType[*gosip.SPError](err); ok {
		return sourceError.StatusCode
	}
	return 0
}

func sharePointRequest(ctx context.Context) *api.RequestConfig {
	return &api.RequestConfig{Context: ctx, Headers: map[string]string{"Accept": "application/json;odata=nometadata", "X-Gosip-NoRetry": "true"}}
}

func (s *SharePoint) metadata(ctx context.Context, client *gosip.SPClient, key, revision string) (sharePointItem, error) {
	var item sharePointItem
	id, err := confluenceID(key)
	if err != nil || revision == "" {
		return item, ErrSourceChanged
	}
	address := s.endpoint + "(" + strconv.Itoa(id) + ")?$expand=File&$select=Id,FileSystemObjectType,File/ETag,File/Name,File/Length,File/Exists"
	data, err := api.NewHTTPClient(client).Get(address, sharePointRequest(ctx))
	if err != nil {
		if status := sharePointStatus(err); status == 403 || status == 404 {
			return item, ErrSourceChanged
		}
		return item, ErrSourceUnavailable
	}
	if json.Unmarshal(data, &item) != nil || item.ID != id || item.ObjectType != 0 || !item.File.Exists || item.File.ETag != revision {
		return item, ErrSourceChanged
	}
	return item, nil
}

func (s *SharePoint) download(ctx context.Context, client *gosip.SPClient, key string) ([]byte, error) {
	id, err := confluenceID(key)
	if err != nil {
		return nil, ErrSourceChanged
	}
	data, err := api.NewFile(client, s.endpoint+"("+strconv.Itoa(id)+")/File", sharePointRequest(ctx)).Download()
	if err != nil {
		if status := sharePointStatus(err); status == 403 || status == 404 {
			return nil, ErrSourceChanged
		}
		return nil, ErrSourceUnavailable
	}
	if len(data) == 0 || len(data) > MaxSourceBytes {
		return nil, ErrSourceUnavailable
	}
	return data, nil
}

// Authorize probes actual file download permission, not sharing-link metadata.
// This also covers source restrictions that allow metadata but forbid download.
func (s *SharePoint) Authorize(ctx context.Context, key, revision string) (rag.ACL, error) {
	acl := rag.ACL{Tenant: s.config.Tenant, KnowledgeBase: s.config.KnowledgeBase, Document: key, CheckedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := s.metadata(ctx, s.reader, key, revision); err != nil {
		return acl, err
	}
	names := make([]string, 0, len(s.groups))
	for name := range s.groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		_, err := s.download(ctx, s.groups[name], key)
		if errors.Is(err, ErrSourceChanged) {
			continue
		}
		if err != nil {
			return acl, err
		}
		if _, err = s.metadata(ctx, s.groups[name], key, revision); err != nil {
			return acl, err
		}
		acl.Groups = append(acl.Groups, name)
	}
	if _, err := s.metadata(ctx, s.reader, key, revision); err != nil {
		return acl, err
	}
	return acl, nil
}

// Fetch loads exact-current bytes for network-isolated parsing and rechecks version.
func (s *SharePoint) Fetch(ctx context.Context, key, revision string) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	acl, err := s.Authorize(ctx, key, revision)
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{ACL: acl, Revision: revision}
	if len(acl.Groups) == 0 {
		return out, nil
	}
	item, err := s.metadata(ctx, s.reader, key, revision)
	if err != nil {
		return Snapshot{}, err
	}
	format := strings.ToLower(strings.TrimPrefix(path.Ext(item.File.Name), "."))
	if format != pdfFormat && format != docxFormat && format != htmlFormat && format != markdownFormat {
		return Snapshot{}, ErrSourceUnavailable
	}
	size, err := strconv.Atoi(item.File.Length)
	if err != nil || size < 1 || size > MaxSourceBytes {
		return Snapshot{}, ErrSourceUnavailable
	}
	data, err := s.download(ctx, s.reader, key)
	if err != nil || len(data) != size {
		return Snapshot{}, ErrSourceUnavailable
	}
	if _, err = s.metadata(ctx, s.reader, key, revision); err != nil {
		return Snapshot{}, err
	}
	sum := sha256.Sum256(data)
	out.Bytes, out.Format, out.SHA256 = data, format, hex.EncodeToString(sum[:])
	return out, nil
}

// Close releases idle connections when credentials or provider authorization change.
func (s *SharePoint) Close() { s.transport.CloseIdleConnections() }
