//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type roleCell struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Role     string `json:"role"`
	Resource string `json:"resource"`
	Verb     string `json:"verb"`
	Allow    bool   `json:"expectedAllow"`
}

var tenantWritable = map[string]bool{"models": true, "inferenceendpoints": true, "serverlessendpoints": true, "gpupods": true, "networkvolumes": true, "sandboxpools": true, "apikeys": true}

func roleMatrix() []roleCell {
	var cells []roleCell
	resources := []string{"models", "clustermodels", "modelapprovals", "inferenceendpoints", "serverlessendpoints", "gpupods", "networkvolumes", "sandboxpools", "apikeys", "usagepolicies", "ratecards", "gpuclasses", "gpupodtemplates"}
	for _, source := range []string{"tenant-aicust1", "tenant-aicust2"} {
		for _, target := range []string{"tenant-aicust1", "tenant-aicust2"} {
			for _, role := range []string{"provider-admin", "tenant-admin", "tenant-viewer", "tenant-developer", "other-tenant"} {
				for _, resource := range resources {
					for _, verb := range []string{"create", "get", "update", "delete"} {
						allow := role == "provider-admin" || source == target && role != "other-tenant" && (verb == "get" || role == "tenant-admin" && tenantWritable[resource])
						cells = append(cells, roleCell{source, target, role, resource, verb, allow})
					}
				}
				for _, special := range []struct{ resource, verb string }{{"key-material", "get"}, {"secrets", "get"}, {"pods/exec", "create"}, {"usage/billing", "get"}} {
					allow := special.resource != "key-material" && (role == "provider-admin" || special.resource == "usage/billing" && source == target && role != "other-tenant")
					cells = append(cells, roleCell{source, target, role, special.resource, special.verb, allow})
				}
			}
		}
	}
	return cells
}
func TestLocalRoleMatrix(t *testing.T) {
	cells := roleMatrix()
	if len(cells) != 1120 {
		t.Fatalf("got %d cells", len(cells))
	}
	seen := map[roleCell]bool{}
	for _, c := range cells {
		if seen[c] {
			t.Fatal("duplicate cell")
		}
		seen[c] = true
		if c.Role != "provider-admin" && c.Source != c.Target && c.Allow {
			t.Fatal("cross-tenant allow")
		}
		if c.Resource == "key-material" && c.Allow {
			t.Fatal("key material disclosure allowed")
		}
	}
}
func TestR_RoleMatrix(t *testing.T) {
	if os.Getenv("COZYAI_E2E") != "1" {
		t.Skip("stand access disabled")
	}
	r := &result{ID: "R", Status: "blocked", Started: time.Now().UTC(), Threshold: "1120 role/action/direction cells; zero unexpected allows or denials", Measured: map[string]any{}, Evidence: []string{"R-matrix.json"}}
	suite.results["R"] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
		}
	})
	cells := roleMatrix()
	b, _ := json.MarshalIndent(cells, "", "  ")
	if err := os.WriteFile(filepath.Join(suite.dir, "R-matrix.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("COZYAI_E2E_IDENTITIES")
	if path == "" {
		r.Reason = "real role credential files are required; no synthetic role bindings are created"
		t.Skip(r.Reason)
	}
	// JSON maps source/role to a private kubeconfig for that real identity.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("cannot read identities")
	}
	var identities map[string]string
	if json.Unmarshal(raw, &identities) != nil {
		t.Fatal("invalid identities JSON")
	}
	checked := 0
	for _, cell := range cells {
		if cell.Resource == "key-material" || cell.Resource == "usage/billing" {
			continue
		}
		key := cell.Source + "/" + cell.Role
		identity, ok := identities[key]
		if !ok {
			t.Fatalf("missing identity %s", key)
		}
		cfg, err := clientcmd.BuildConfigFromFlags("", identity)
		if err != nil {
			t.Fatal("cannot load identity config")
		}
		cfg.Timeout = 20 * time.Second
		// Credential files must target the same management API as workshop.txt.
		mgmt, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: filepath.Join(os.Getenv("HOME"), "workshop.txt")}, &clientcmd.ConfigOverrides{CurrentContext: "admin@workshop"}).ClientConfig()
		if err != nil || cfg.Host != mgmt.Host {
			t.Fatal("identity targets a different API server")
		}
		client, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			t.Fatal("cannot create tenant client")
		}
		group, resource, subresource := "ai.aenix.io", cell.Resource, ""
		if resource == "secrets" {
			group = ""
		}
		if resource == "pods/exec" {
			group = ""
			resource = "pods"
			subresource = "exec"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: cell.Target, Group: group, Resource: resource, Subresource: subresource, Verb: cell.Verb}}}, metav1.CreateOptions{})
		cancel()
		if err != nil {
			t.Fatalf("authorization review failed for %s", key)
		}
		checked++
		if review.Status.Allowed != cell.Allow {
			t.Errorf("%s -> %s %s %s allowed=%t want=%t", key, cell.Target, cell.Verb, cell.Resource, review.Status.Allowed, cell.Allow)
		}
	}
	r.Measured["authorizationCells"] = checked
	r.Status = "partial"
	r.Reason = "Kubernetes authorization projection executed; real CRUD, public key/billing and UI probes remain required"
}
