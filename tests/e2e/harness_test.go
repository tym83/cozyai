//go:build e2e

package e2e

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

//go:embed catalog.json
var catalogData []byte

type scenario struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Components []string `json:"components"`
	Steps      string   `json:"steps"`
	Threshold  string   `json:"threshold"`
	Evidence   string   `json:"evidence"`
}
type result struct {
	ID        string         `json:"id"`
	Status    string         `json:"status"`
	Reason    string         `json:"reason,omitempty"`
	Started   time.Time      `json:"started"`
	Finished  time.Time      `json:"finished"`
	Threshold string         `json:"threshold"`
	Measured  map[string]any `json:"measured"`
	Evidence  []string       `json:"evidence"`
}

var suite = struct {
	sync.Mutex
	dir        string
	results    map[string]*result
	components map[string]string
	images     map[string]string
}{results: map[string]*result{}, components: map[string]string{}, images: map[string]string{}}

func TestMain(m *testing.M) {
	if os.Getenv("COZYAI_E2E") == "1" {
		suite.dir = filepath.Join("out", time.Now().UTC().Format("20060102T150405.000000000Z"))
		if err := os.MkdirAll(suite.dir, 0700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("Acceptance artifacts:", suite.dir)
	}
	code := m.Run()
	if suite.dir != "" {
		var ids []string
		for id := range suite.results {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		summary := "# Stand acceptance run\n\nBlocked and unimplemented checks are not passes.\n\n| ID | Status | Reason | Threshold | Evidence |\n|---|---|---|---|---|\n"
		for _, id := range ids {
			r := suite.results[id]
			b, err := json.MarshalIndent(r, "", "  ")
			if err != nil {
				panic(err)
			}
			if err = os.WriteFile(filepath.Join(suite.dir, id+".json"), append(b, '\n'), 0600); err != nil {
				panic(err)
			}
			summary += fmt.Sprintf("| %s | %s | %s | %s | [%s.json](%s.json) |\n", id, r.Status, cell(r.Reason), cell(r.Threshold), id, id)
			if r.Status != "pass" {
				code = 1
			}
		}
		if len(ids) == 0 {
			code = 1
		}
		if err := os.WriteFile(filepath.Join(suite.dir, "SUMMARY.md"), []byte(summary), 0600); err != nil {
			panic(err)
		}
	}
	os.Exit(code)
}
func cell(s string) string { return strings.NewReplacer("|", "/", "\n", " ").Replace(s) }
func catalog() []scenario {
	var scenarios []scenario
	if err := json.Unmarshal(catalogData, &scenarios); err != nil {
		panic(err)
	}
	return scenarios
}
func runScenario(t *testing.T, id string) {
	t.Helper()
	if os.Getenv("COZYAI_E2E") != "1" {
		t.Skip("stand access disabled; set COZYAI_E2E=1")
	}
	var s scenario
	for _, candidate := range catalog() {
		if candidate.ID == id {
			s = candidate
			break
		}
	}
	if s.ID == "" {
		t.Fatal("unknown scenario", id)
	}
	r := &result{ID: id, Status: "running", Started: time.Now().UTC(), Threshold: s.Threshold, Measured: map[string]any{}, Evidence: []string{}}
	suite.results[id] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
			if r.Reason == "" {
				r.Reason = "Scenario assertion failed; inspect the verbose run log"
			}
		}
		if r.Status == "running" {
			r.Status = "pass"
		}
		// Preserve completed evidence even if a later scenario times out.
		data, err := json.MarshalIndent(r, "", "  ")
		if err == nil {
			err = os.WriteFile(filepath.Join(suite.dir, id+".json"), append(data, '\n'), 0600)
		}
		if err != nil {
			t.Error("persist scenario result", err)
		}
	})
	// A stand run can overlap the next merged component deployment. Resolve
	// readiness and immutable source again for each sequential scenario.
	suite.components = map[string]string{}
	suite.images = map[string]string{}
	var missing []string
	for _, component := range s.Components {
		state := componentState(component)
		r.Measured[component] = state
		base, _, _ := strings.Cut(component, "/")
		if image := suite.images[base]; image != "" {
			r.Measured[base+"Image"] = image
		}
		if state != "ready" {
			missing = append(missing, component+": "+state)
		}
	}
	if len(missing) > 0 {
		r.Status = "blocked"
		r.Reason = strings.Join(missing, "; ")
		t.Skip(r.Reason)
	}
	driver := drivers[id]
	if driver == nil {
		r.Status = "unimplemented"
		r.Reason = "scenario procedure documented; automated driver not implemented"
		t.Skip(r.Reason)
	}
	driver(t, r)
}
func componentState(component string) string {
	if state, ok := suite.components[component]; ok {
		return state
	}
	if base, feature, ok := strings.Cut(component, "/"); ok {
		state := componentState(base)
		if state != "ready" {
			return state
		}
		raw, err := kube("cozy-ai", "get", "deployment", "cozyai-"+base, "-o", "jsonpath={.spec.template.spec.containers[0].image}")
		image := string(raw)
		_, revision, tagged := strings.Cut(image, ":sha-")
		if err != nil || !tagged || len(revision) != 40 {
			return "deployed source revision unavailable for capability check"
		}
		ctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		source, err := exec.CommandContext(ctx, "git", "show", revision+":cmd/controller/main.go").Output()
		if err != nil {
			return "deployed controller source unavailable locally"
		}
		if !strings.Contains(string(source), "/internal/controller/"+feature+"\"") || !strings.Contains(string(source), feature+".Setup") {
			state = "reconciler absent in deployed revision " + revision[:12]
		}
		suite.components[component] = state
		return state
	}
	// A previous scenario may deliberately restart a gateway Pod. Wait for
	// recovery instead of skipping subsequent scenarios on a transient read.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		state := deploymentState(component)
		if (state != "deployment not ready" && state != "Kubernetes read failed") || time.Now().After(deadline) {
			suite.components[component] = state
			return state
		}
		time.Sleep(2 * time.Second)
	}
}

func deploymentState(component string) string {
	b, err := kube("cozy-ai", "get", "deployment", "cozyai-"+component, "--ignore-not-found", "-o", "json")
	state := "deployment absent"
	if err != nil {
		state = "Kubernetes read failed"
	} else if len(strings.TrimSpace(string(b))) > 0 {
		var d struct {
			Metadata struct{ Generation int64 }
			Spec     struct {
				Replicas int
				Template struct {
					Spec struct{ Containers []struct{ Image string } }
				}
			}
			Status struct {
				ObservedGeneration int64
				AvailableReplicas  int
				UpdatedReplicas    int
			}
		}
		if json.Unmarshal(b, &d) != nil {
			state = "invalid deployment response"
		} else if d.Spec.Replicas > 0 && d.Status.AvailableReplicas >= d.Spec.Replicas && d.Status.UpdatedReplicas == d.Spec.Replicas && d.Status.ObservedGeneration >= d.Metadata.Generation {
			state = "ready"
			if len(d.Spec.Template.Spec.Containers) > 0 {
				suite.images[component] = d.Spec.Template.Spec.Containers[0].Image
			}
		} else {
			state = "deployment not ready"
		}
	}
	return state
}
func kube(namespace string, args ...string) ([]byte, error) {
	switch namespace {
	case "cozy-ai", "tenant-aiprov", "tenant-aicust1", "tenant-aicust2":
	default:
		return nil, fmt.Errorf("namespace outside stand allowlist")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	argv := []string{"--kubeconfig", filepath.Join(home, "workshop.txt"), "--context", "admin@workshop", "--request-timeout=30s", "-n", namespace}
	out, err := exec.CommandContext(ctx, "kubectl", append(argv, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl operation failed (output redacted)")
	}
	return out, nil
}

// HTTP evidence contains status and measured values only, never credentials or raw bodies.
func exchange(ctx context.Context, base, path, method, token string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("HTTP transport failed (details redacted)")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if len(b) > 4<<20 {
		return resp.StatusCode, nil, fmt.Errorf("response exceeds limit")
	}
	return resp.StatusCode, b, err
}

var drivers = map[string]func(*testing.T, *result){}
