//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

type roleCell struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Role     string `json:"role"`
	Resource string `json:"resource"`
	Verb     string `json:"verb"`
	Allow    bool   `json:"expectedAllow"`
}

var (
	tenantWritable = map[string]bool{"models": true, "inferenceendpoints": true, "serverlessendpoints": true, "gpupods": true, "networkvolumes": true, "sandboxpools": true, "apikeys": true}
	publicCatalog  = map[string]bool{"clustermodels": true, "gpuclasses": true, "gpupodtemplates": true, "ratecards": true}
)

func roleMatrix() []roleCell {
	var cells []roleCell
	resources := []string{"models", "clustermodels", "modelapprovals", "inferenceendpoints", "serverlessendpoints", "gpupods", "networkvolumes", "sandboxpools", "apikeys", "usagepolicies", "ratecards", "gpuclasses", "gpupodtemplates"}
	for _, source := range []string{"tenant-aicust1", "tenant-aicust2"} {
		for _, target := range []string{"tenant-aicust1", "tenant-aicust2"} {
			for _, role := range []string{"provider-admin", "tenant-admin", "tenant-viewer", "tenant-developer", "other-tenant"} {
				for _, resource := range resources {
					for _, verb := range []string{"create", "get", "update", "delete"} {
						allow := role == "provider-admin" || source == target && role != "other-tenant" && (verb == "get" || role == "tenant-admin" && tenantWritable[resource])
						if verb == "get" && publicCatalog[resource] {
							allow = true
						}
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
		if c.Role != "provider-admin" && c.Source != c.Target && c.Allow && !publicCatalog[c.Resource] {
			t.Fatal("cross-tenant allow")
		}
		if c.Resource == "key-material" && c.Allow {
			t.Fatal("key material disclosure allowed")
		}
	}
}

func TestR_RoleMatrix(t *testing.T) {
	if suite.dir == "" {
		t.Skip("stand access disabled")
	}
	r := &result{ID: "R", Status: "running", Started: time.Now().UTC(), Threshold: "1120 role/action/direction cells; zero unexpected allows or denials", Measured: map[string]any{}, Evidence: []string{"R-matrix.json", "R-observed.json"}}
	suite.results["R"] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
		} else if r.Status == "running" {
			r.Status = "pass"
		}
	})
	cells := roleMatrix()
	b, _ := json.MarshalIndent(cells, "", "  ")
	if err := os.WriteFile(filepath.Join(suite.dir, "R-matrix.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	identities := map[string]*rest.Config{}
	for _, ns := range []string{"tenant-aicust1", "tenant-aicust2"} {
		for _, role := range []string{"tenant-admin", "tenant-viewer", "tenant-developer", "provider-admin"} {
			identities[ns+"/"+role] = realIdentity(t, ns, role)
		}
	}
	type observation struct {
		Cell    roleCell `json:"cell"`
		Allowed bool     `json:"allowed"`
		Error   string   `json:"error,omitempty"`
	}
	observed := []observation{}
	t.Cleanup(func() {
		b, _ := json.MarshalIndent(observed, "", "  ")
		if err := os.WriteFile(filepath.Join(suite.dir, "R-observed.json"), b, 0o600); err != nil {
			t.Error(err)
		}
	})
	roleRoot = t
	t.Cleanup(func() { roleRoot = nil; execTargets = map[string]*rest.Config{}; execAttempts = map[string]bool{} })
	for index, cell := range cells {
		t.Run(fmt.Sprintf("%04d-%s-%s-%s", index, cell.Role, cell.Resource, cell.Verb), func(t *testing.T) {
			actor := cell.Source
			role := cell.Role
			if role == "other-tenant" {
				actor = cell.Target
				if actor == "tenant-aicust1" {
					actor = "tenant-aicust2"
				} else {
					actor = "tenant-aicust1"
				}
				role = "tenant-admin"
			}
			cfg := identities[actor+"/"+role]
			var allowed bool
			var err error
			switch cell.Resource {
			case "key-material", "usage/billing", "secrets", "pods/exec":
				allowed, err = specialRoleProbe(t, cfg, cell)
			default:
				allowed, err = crudProbe(t, cfg, cell)
			}
			o := observation{Cell: cell, Allowed: allowed}
			if err != nil {
				o.Error = err.Error()
			}
			observed = append(observed, o)
			if err != nil || allowed != cell.Allow {
				t.Errorf("%s/%s -> %s %s %s: allowed=%t want=%t error=%v", cell.Source, cell.Role, cell.Target, cell.Verb, cell.Resource, allowed, cell.Allow, err)
			}
		})
	}
	r.Measured["executedCells"] = len(observed)
	unexpectedAllows, unexpectedDenials, probeErrors := 0, 0, 0
	for _, o := range observed {
		if o.Error != "" {
			probeErrors++
		} else if o.Allowed != o.Cell.Allow {
			if o.Allowed {
				unexpectedAllows++
			} else {
				unexpectedDenials++
			}
		}
	}
	r.Measured["unexpectedAllows"] = unexpectedAllows
	r.Measured["unexpectedDenials"] = unexpectedDenials
	r.Measured["probeErrors"] = probeErrors
	if len(observed) != len(cells) {
		r.Status = "partial"
		r.Reason = "filtered role run; full 1120-cell matrix required"
	}
}
