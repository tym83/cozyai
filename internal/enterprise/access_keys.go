package enterprise

import (
	"context"
	"encoding/json"
	"fmt"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"io"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net/http"
	"net/url"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sort"
	"strings"
	"time"
)

// KeyGrant excludes credentials, hashes, prefixes and Secret references.
type KeyGrant struct {
	Name          string          `json:"name"`
	ID            string          `json:"id,omitempty"`
	Source        string          `json:"source"`
	Owner         api.APIKeyOwner `json:"owner"`
	AllowedModels []string        `json:"allowedModels"`
	AllowedCIDRs  []string        `json:"allowedCIDRs"`
	ExpiresAt     *metav1.Time    `json:"expiresAt,omitempty"`
	RevokedAt     *time.Time      `json:"revokedAt,omitempty"`
}
type AccessEvidence struct {
	RBAC                []AccessGrant `json:"rbac"`
	DeclaredKeys        []KeyGrant    `json:"declaredKeys"`
	RuntimeKeys         []KeyGrant    `json:"runtimeKeys"`
	RuntimeKeysIncluded bool          `json:"runtimeKeysIncluded"`
}

func DeclaredKeyGrants(ctx context.Context, c client.Reader, ns string) ([]KeyGrant, error) {
	var keys api.APIKeyList
	if err := c.List(ctx, &keys, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	out := []KeyGrant{}
	for _, key := range keys.Items {
		out = append(out, KeyGrant{Name: key.Name, Source: "Kubernetes declaration", Owner: key.Spec.Owner, AllowedModels: key.Spec.AllowedModels, AllowedCIDRs: key.Spec.AllowedCIDRs, ExpiresAt: key.Spec.ExpiresAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GatewayKeyGrants reads the existing authenticated admin API. No database or
// key-material permission is required; redirects never receive the bearer token.
func GatewayKeyGrants(ctx context.Context, httpClient *http.Client, base, token, ns string) ([]KeyGrant, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || token == "" || ns == "" {
		return nil, fmt.Errorf("HTTPS gateway URL, token and tenant required")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/admin/v1/keys"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Tenant", ns)
	c := http.Client{Timeout: 30 * time.Second}
	if httpClient != nil {
		c = *httpClient
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway access export returned HTTP %d", response.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(response.Body, (16<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 16<<20 {
		return nil, fmt.Errorf("gateway key export exceeds 16 MiB")
	}
	var result struct {
		Object string `json:"object"`
		Data   []struct {
			ID        string         `json:"id"`
			Name      string         `json:"name"`
			Tenant    string         `json:"tenant"`
			Source    string         `json:"source"`
			Spec      api.APIKeySpec `json:"spec"`
			RevokedAt *time.Time     `json:"revokedAt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	if result.Object != "list" || result.Data == nil {
		return nil, fmt.Errorf("invalid gateway key list")
	}
	out := []KeyGrant{}
	for _, key := range result.Data {
		if key.Tenant != ns {
			return nil, fmt.Errorf("gateway returned a foreign tenant key")
		}
		out = append(out, KeyGrant{Name: key.Name, ID: key.ID, Source: key.Source, Owner: key.Spec.Owner, AllowedModels: key.Spec.AllowedModels, AllowedCIDRs: key.Spec.AllowedCIDRs, ExpiresAt: key.Spec.ExpiresAt, RevokedAt: key.RevokedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
