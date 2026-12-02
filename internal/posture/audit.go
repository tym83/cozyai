// Package posture checks namespace objects against the platform CIS profile.
// It does not claim to audit node configuration or the Kubernetes control plane.
package posture

import (
	"encoding/json"
	"fmt"
	"github.com/tym83/cozyai/internal/security"
	"io"
	"net/netip"
	"strings"

	"k8s.io/apimachinery/pkg/util/yaml"
)

type Finding struct {
	Object  string `json:"object"`
	Control string `json:"control"`
	Message string `json:"message"`
}
type Report struct {
	Objects  int       `json:"objects"`
	Pods     int       `json:"podTemplates"`
	Findings []Finding `json:"findings"`
}
type Options struct {
	PrivateOnly  bool
	IngressClass string
	CorporateCA  bool
	Proxy        bool
}
type object = map[string]any

func obj(v any) object { m, _ := v.(map[string]any); return m }
func list(v any) []any { s, _ := v.([]any); return s }
func str(v any) string { s, _ := v.(string); return s }
func at(m object, keys ...string) any {
	var v any = m
	for _, k := range keys {
		v = obj(v)[k]
	}
	return v
}
func Decode(r io.Reader) ([]object, error) {
	d := yaml.NewYAMLOrJSONDecoder(r, 4096)
	var out []object
	for {
		var m object
		err := d.Decode(&m)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(m) == 0 {
			continue
		}
		if str(m["kind"]) == "List" {
			for _, item := range list(m["items"]) {
				out = append(out, obj(item))
			}
		} else {
			out = append(out, m)
		}
	}
}
func Audit(objects []object, opts Options) Report {
	r := Report{Findings: []Finding{}}
	for _, m := range objects {
		r.Objects++
		kind := str(m["kind"])
		id := kind + "/" + str(at(m, "metadata", "name"))
		fail := func(control, msg string) { r.Findings = append(r.Findings, Finding{id, control, msg}) }
		spec := obj(m["spec"])
		if opts.PrivateOnly {
			if kind == "NetworkPolicy" {
				for _, rule := range list(spec["egress"]) {
					peers := list(obj(rule)["to"])
					if len(peers) == 0 {
						fail("K8.egress", "unrestricted egress forbidden")
					}
					for _, peer := range peers {
						if block := obj(obj(peer)["ipBlock"]); block != nil && !security.PrivateCIDR(str(block["cidr"])) {
							fail("K8.egress", "public egress CIDR forbidden")
						}
					}
				}
			}

			if kind == "Ingress" && (opts.IngressClass == "" || str(spec["ingressClassName"]) != opts.IngressClass) {
				fail("K8.ingress", "ingress must use the explicit internal class")
			}
			if kind == "Service" && (spec["type"] == "LoadBalancer" || spec["type"] == "NodePort" || len(list(spec["externalIPs"])) > 0) {
				fail("K8.service", "public service exposure is forbidden")
			}
			for _, ingress := range list(at(m, "status", "loadBalancer", "ingress")) {
				address := str(obj(ingress)["ip"])
				ip, err := netip.ParseAddr(address)
				if obj(ingress)["hostname"] != nil || err != nil || !ip.IsPrivate() {
					fail("K8.address", "load balancer must have a verified private IP (hostnames require independent resolution)")
				}
			}
		}
		var pod object
		switch kind {
		case "Pod":
			pod = spec
		case "Deployment", "StatefulSet", "DaemonSet", "Job", "ReplicaSet":
			pod = obj(at(spec, "template", "spec"))
		case "CronJob":
			pod = obj(at(spec, "jobTemplate", "spec", "template", "spec"))
		}
		if pod == nil {
			continue
		}
		r.Pods++
		for _, k := range []string{"hostNetwork", "hostPID", "hostIPC"} {
			if pod[k] == true {
				fail("CIS.5.2", k+" must be false")
			}
		}
		psc := obj(pod["securityContext"])
		for _, v := range list(pod["volumes"]) {
			if obj(v)["hostPath"] != nil {
				fail("CIS.5.2.hostPath", "hostPath volumes are forbidden")
			}
		}
		containers := append(append([]any{}, list(pod["containers"])...), list(pod["initContainers"])...)
		containers = append(containers, list(pod["ephemeralContainers"])...)
		for _, c := range containers {
			c := obj(c)
			sc := obj(c["securityContext"])
			name := str(c["name"])
			check := func(ok bool, control, msg string) {
				if !ok {
					fail(control, name+": "+msg)
				}
			}
			nonroot := sc["runAsNonRoot"]
			if nonroot == nil {
				nonroot = psc["runAsNonRoot"]
			}
			uid := sc["runAsUser"]
			if uid == nil {
				uid = psc["runAsUser"]
			}
			check(nonroot == true && fmt.Sprint(uid) != "0", "CIS.5.2.nonroot", "runAsNonRoot required; UID 0 forbidden")
			check(sc["privileged"] != true, "CIS.5.2.privileged", "privileged forbidden")
			check(sc["allowPrivilegeEscalation"] == false, "CIS.5.2.escalation", "allowPrivilegeEscalation must be false")
			check(sc["readOnlyRootFilesystem"] == true, "CIS.5.2.rootfs", "read-only root filesystem required")
			drops := list(at(sc, "capabilities", "drop"))
			all := false
			for _, d := range drops {
				all = all || d == "ALL"
			}
			check(all && len(list(at(sc, "capabilities", "add"))) == 0, "CIS.5.2.capabilities", "drop ALL and add no capabilities")
			sec := str(at(sc, "seccompProfile", "type"))
			if sec == "" {
				sec = str(at(psc, "seccompProfile", "type"))
			}
			check(sec == "RuntimeDefault", "CIS.5.7.seccomp", "RuntimeDefault seccomp required")
			env := map[string]string{}
			for _, e := range list(c["env"]) {
				env[str(obj(e)["name"])] = str(obj(e)["value"])
			}
			if opts.CorporateCA {
				check(env["SSL_CERT_FILE"] == "/etc/cozyai/corporate-ca/ca-bundle.crt", "K8.ca", "corporate CA environment missing")
			}
			if opts.Proxy {
				check(strings.HasPrefix(env["HTTPS_PROXY"], "http"), "K8.proxy", "HTTPS_PROXY missing")
			}
		}
	}
	if r.Pods == 0 {
		r.Findings = append(r.Findings, Finding{"input", "CIS.coverage", "no pod templates inspected"})
	}
	return r
}
func Write(w io.Writer, r Report) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}
