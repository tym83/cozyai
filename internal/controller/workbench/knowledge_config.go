package workbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const RuntimeConfigName = "cozyai-workbench-runtime"

// KnowledgeRuntime is provider-owned configuration in the controller namespace.
// Each data key is <tenant>.json. Secret references are workload-local; no secret
// material crosses the management API or enters generated configurations.
type KnowledgeRuntime struct {
	AuditURL          string                `json:"auditURL"`
	AuditTokenSecret  string                `json:"auditTokenSecret"`
	AuditStorageClass string                `json:"auditStorageClass"`
	Image             string                `json:"image"`
	GatewayURL        string                `json:"gatewayURL"`
	QdrantURL         string                `json:"qdrantURL"`
	IssuerURL         string                `json:"issuerURL"`
	Audience          string                `json:"audience"`
	Group             string                `json:"group"`
	ReadKeySecret     string                `json:"readKeySecret"`
	WriteKeySecret    string                `json:"writeKeySecret"`
	ServingTLSSecret  string                `json:"servingTLSSecret"`
	ClientTLSSecret   string                `json:"clientTLSSecret"`
	TrustBundleSecret string                `json:"trustBundleSecret"`
	Egress            []api.WorkbenchEgress `json:"egress"`
}

func parseKnowledgeRuntime(raw string) (KnowledgeRuntime, error) {
	var c KnowledgeRuntime
	if len(raw) == 0 || len(raw) > 1<<20 {
		return c, errors.New("provider runtime configuration is absent or oversized")
	}
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, errors.New("provider runtime configuration is invalid")
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return c, errors.New("provider runtime configuration has trailing data")
	}
	if !pinnedImage.MatchString(c.Image) || c.Audience == "" || c.Group == "" {
		return c, errors.New("pinned image, audience and organization group are required")
	}
	for _, s := range []string{c.GatewayURL, c.QdrantURL, c.IssuerURL, c.AuditURL} {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return c, errors.New("provider upstream URLs must be HTTPS without credentials, query or fragment")
		}
	}
	for _, name := range []string{c.ReadKeySecret, c.WriteKeySecret, c.ServingTLSSecret, c.ClientTLSSecret, c.TrustBundleSecret, c.AuditTokenSecret} {
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return c, errors.New("workload Secret names are required")
		}
	}
	if len(validation.IsDNS1123Subdomain(c.AuditStorageClass)) != 0 {
		return c, errors.New("encrypted audit storage class is required")
	}
	if c.AuditTokenSecret == c.ReadKeySecret || c.AuditTokenSecret == c.WriteKeySecret {
		return c, errors.New("audit credentials require a separate Secret")
	}
	if c.ReadKeySecret == c.WriteKeySecret {
		return c, errors.New("reader and writer credentials require separate Secrets")
	}
	if len(c.Egress) == 0 || len(c.Egress) > 64 {
		return c, errors.New("explicit upstream egress rules are required")
	}
	for _, rule := range c.Egress {
		p, err := netip.ParsePrefix(rule.CIDR)
		if err != nil || p.Bits() == 0 || rule.Port < 1 || rule.Port > 65535 {
			return c, errors.New("egress requires a specific CIDR and TCP port")
		}
	}
	return c, nil
}
