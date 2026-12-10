package security

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// WorkloadPolicy is configured by the controller Deployment, itself GitOps-owned.
// Bundle is projected into each workload namespace before the pod is applied.
type WorkloadPolicy struct {
	configurationError                         string
	PrivateEgressCIDRs                         []string
	HTTPProxy, HTTPSProxy, NoProxy, BundleFile string
	PrivateOnly                                bool
	IngressClass                               string
}

// WorkloadPolicyFromEnv reads controller-owned policy settings.
func WorkloadPolicyFromEnv() WorkloadPolicy {
	mode := os.Getenv("COZYAI_PRIVATE_ONLY")
	p := WorkloadPolicy{PrivateEgressCIDRs: strings.FieldsFunc(os.Getenv("COZYAI_PRIVATE_EGRESS_CIDRS"), func(r rune) bool { return r == ',' }), HTTPProxy: os.Getenv("COZYAI_WORKLOAD_HTTP_PROXY"), HTTPSProxy: os.Getenv("COZYAI_WORKLOAD_HTTPS_PROXY"), NoProxy: os.Getenv("COZYAI_WORKLOAD_NO_PROXY"), BundleFile: os.Getenv("COZYAI_WORKLOAD_CA_FILE"), PrivateOnly: mode == trueValue, IngressClass: os.Getenv("COZYAI_INTERNAL_INGRESS_CLASS")}
	if mode != "" && mode != trueValue && mode != "false" {
		p.configurationError = "COZYAI_PRIVATE_ONLY must be true or false"
	}
	return p
}

// Validate rejects incomplete or unsafe bank policy settings.
func (p WorkloadPolicy) Validate() error {
	if p.configurationError != "" {
		return fmt.Errorf("%s", p.configurationError)
	}
	for _, cidr := range p.PrivateEgressCIDRs {
		if !PrivateCIDR(cidr) {
			return fmt.Errorf("private-only requires private egress CIDR: %s", cidr)
		}
	}
	if p.PrivateOnly && p.IngressClass == "" {
		return errors.New("private-only requires internal ingress class")
	}
	for _, raw := range []string{p.HTTPProxy, p.HTTPSProxy} {
		if raw != "" {
			u, e := url.Parse(raw)
			if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
				return errors.New("corporate proxy must be HTTP(S), without embedded credentials")
			}
		}
	}
	return nil
}

// Mutate applies corporate configuration to every nested PodSpec, including
// init containers and third-party CRD podTemplate fields. Reserved fields are
// overwritten so tenant env entries cannot silently bypass corporate policy.
func (p WorkloadPolicy) Mutate(u *unstructured.Unstructured) (bool, error) {
	if err := p.Validate(); err != nil {
		return false, err
	}
	if p.PrivateOnly {
		if err := p.enforcePrivate(u); err != nil {
			return false, err
		}
	}
	spec, _ := u.Object["spec"].(map[string]any)
	return p.mutateNestedPods(spec), nil
}

func (p WorkloadPolicy) mutateNestedPods(spec map[string]any) bool {
	found := false
	var visit func(map[string]any)
	visit = func(m map[string]any) {
		if _, ok := m["containers"].([]any); ok {
			found = true
			p.mutatePod(m)
			return
		}
		for _, v := range m {
			switch v := v.(type) {
			case map[string]any:
				visit(v)
			case []any:
				for _, child := range v {
					if obj, ok := child.(map[string]any); ok {
						visit(obj)
					}
				}
			}
		}
	}
	visit(spec)
	return found
}

func upsert(v any, item map[string]any) []any {
	items, _ := v.([]any)
	out := make([]any, 0, len(items)+1)
	for _, existing := range items {
		m, _ := existing.(map[string]any)
		if m[nameField] != item[nameField] {
			out = append(out, existing)
		}
	}
	return append(out, item)
}

// PrivateCIDR accepts only complete RFC1918/ULA subnets, never a prefix whose
// first address is private but whose range extends into public address space.
func PrivateCIDR(raw string) bool {
	p, err := netip.ParsePrefix(raw)
	if err != nil {
		return false
	}
	for allowed := range strings.FieldsSeq("10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7") {
		a := netip.MustParsePrefix(allowed)
		if p.Bits() >= a.Bits() && a.Contains(p.Masked().Addr()) {
			return true
		}
	}
	return false
}

// EgressPolicy denies public destinations for every controller-owned pod.
func (p WorkloadPolicy) EgressPolicy(namespace string) *unstructured.Unstructured {
	rules := []any{map[string]any{"to": []any{map[string]any{"namespaceSelector": map[string]any{matchLabelsField: map[string]any{"kubernetes.io/metadata.name": "kube-system"}}, "podSelector": map[string]any{matchLabelsField: map[string]any{"k8s-app": "kube-dns"}}}}, "ports": []any{map[string]any{"port": int64(53), "protocol": "UDP"}, map[string]any{"port": int64(53), "protocol": "TCP"}}}}
	for _, cidr := range p.PrivateEgressCIDRs {
		rules = append(rules, map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": cidr}}}})
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": map[string]any{nameField: "cozyai-private-egress", "namespace": namespace}, "spec": map[string]any{"podSelector": map[string]any{matchLabelsField: map[string]any{"ai.aenix.io/managed": trueValue}}, "policyTypes": []any{"Egress"}, "egress": rules}}}
}

func (p WorkloadPolicy) enforcePrivate(u *unstructured.Unstructured) error {
	switch u.GetKind() {
	case "Ingress":
		if err := unstructured.SetNestedField(u.Object, p.IngressClass, "spec", "ingressClassName"); err != nil {
			return err
		}
	case "Service":
		typ, _, _ := unstructured.NestedString(u.Object, "spec", "type")
		ips, _, _ := unstructured.NestedSlice(u.Object, "spec", "externalIPs")
		if typ == "LoadBalancer" || typ == "NodePort" || len(ips) > 0 {
			return errors.New("private-only forbids external Service exposure")
		}
	case "NetworkPolicy":
		// Kubernetes policies are additive. Reject broad or public IP grants rather
		// than pretending another deny policy can override them.
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "egress")
		return validatePrivateRules(rules)
	}
	return nil
}

func (p WorkloadPolicy) mutatePod(m map[string]any) {
	for _, group := range []string{"containers", "initContainers", "ephemeralContainers"} {
		cs, _ := m[group].([]any)
		for _, value := range cs {
			c, _ := value.(map[string]any)
			if c == nil {
				continue
			}
			p.mutateContainer(c)
		}
	}
	if p.BundleFile != "" {
		m["volumes"] = upsert(m["volumes"], map[string]any{nameField: corporateCAName, "configMap": map[string]any{nameField: corporateCAName, "items": []any{map[string]any{"key": "ca-bundle.crt", "path": "ca-bundle.crt"}}}})
	}
}

func (p WorkloadPolicy) mutateContainer(c map[string]any) {
	env := map[string]string{}
	if p.HTTPProxy != "" || p.HTTPSProxy != "" {
		env["HTTP_PROXY"] = p.HTTPProxy
		env["http_proxy"] = p.HTTPProxy
		env["HTTPS_PROXY"] = p.HTTPSProxy
		env["https_proxy"] = p.HTTPSProxy
		env["NO_PROXY"] = p.NoProxy
		env["no_proxy"] = p.NoProxy
	}
	if p.BundleFile != "" {
		env["SSL_CERT_DIR"] = "/etc/cozyai/corporate-ca"
		for _, key := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "AWS_CA_BUNDLE"} {
			env[key] = "/etc/cozyai/corporate-ca/ca-bundle.crt"
		}
	}
	// Stable ordering avoids spurious SSA updates.
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_DIR", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "AWS_CA_BUNDLE"} {
		if value, ok := env[key]; ok {
			c["env"] = upsert(c["env"], map[string]any{nameField: key, "value": value})
		}
	}
	if p.BundleFile != "" {
		c["volumeMounts"] = upsert(c["volumeMounts"], map[string]any{nameField: corporateCAName, "mountPath": "/etc/cozyai/corporate-ca", "readOnly": true})
	}
}

func validatePrivateRules(rules []any) error {
	for _, rule := range rules {
		r, _ := rule.(map[string]any)
		to, _ := r["to"].([]any)
		if len(to) == 0 {
			return errors.New("private-only forbids unrestricted egress")
		}
		for _, peer := range to {
			m, _ := peer.(map[string]any)
			block, ok := m["ipBlock"].(map[string]any)
			if !ok {
				continue
			}
			raw, _ := block["cidr"].(string)
			if !PrivateCIDR(raw) {
				return fmt.Errorf("private-only rejects non-private egress CIDR %q", raw)
			}
		}
	}
	return nil
}
