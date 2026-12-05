// Package registry exports MLflow draft versions to the scanned Model catalog.
// It cannot issue ModelApproval or create production endpoints.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// Version describes an immutable MLflow draft model version.
type Version struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	RunID   string `json:"run_id"`
	Status  string `json:"status"`
	Tags    []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"tags"`
}

// Client reads one explicit version, never the mutable latest alias.
type Client struct {
	BaseURL, Token string
	Transport      http.RoundTripper
}

var (
	versionNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
	ociReference  = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$`)
)

// Get fetches a bounded version record from the organization registry.
func (c Client) Get(ctx context.Context, name, version string) (Version, error) {
	var out struct {
		ModelVersion Version `json:"model_version"`
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || name == "" || !versionNumber.MatchString(version) || c.Token == "" {
		return Version{}, errors.New("HTTPS endpoint, token, model name and numeric version required")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/2.0/mlflow/model-versions/get"
	u.RawQuery = url.Values{"name": {name}, "version": {version}}.Encode()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Version{}, fmt.Errorf("registry: new request with context: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	h := http.Client{Transport: c.Transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := h.Do(req)
	if err != nil {
		return Version{}, errors.New("MLflow unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Version{}, fmt.Errorf("MLflow returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return Version{}, errors.New("invalid MLflow response size")
	}
	if err = json.Unmarshal(b, &out); err != nil {
		return Version{}, fmt.Errorf("registry: unmarshal: %w", err)
	}
	if out.ModelVersion.Name != name || out.ModelVersion.Version != version || out.ModelVersion.Status != "READY" || out.ModelVersion.RunID == "" {
		return Version{}, errors.New("MLflow version is not the requested ready version")
	}
	return out.ModelVersion, nil
}

// Candidate references an immutable OCI export of weights, not an executable
// MLflow pyfunc/pickle artifact. Tags are untrusted provenance: the Model
// acquisition controller still scans, verifies and computes its own digest.
func Candidate(v Version, namespace, name string) (*api.Model, error) {
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || v.Status != "READY" || v.Name == "" || v.RunID == "" || !versionNumber.MatchString(v.Version) {
		return nil, errors.New("invalid candidate identity")
	}
	tags := map[string]string{}
	for _, tag := range v.Tags {
		if _, exists := tags[tag.Key]; exists {
			return nil, errors.New("duplicate version tag")
		}
		tags[tag.Key] = tag.Value
	}
	ref := tags["cozyai.oci"]
	if !ociReference.MatchString(ref) {
		return nil, errors.New("export weights to immutable OCI and set cozyai.oci")
	}
	format := api.ModelFormat(tags["cozyai.format"])
	if format != "safetensors" && format != "gguf" && format != "onnx" {
		return nil, errors.New("only non-executable safetensors, GGUF or ONNX exports are allowed")
	}
	return &api.Model{TypeMeta: metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: "Model"}, ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{
		api.AnnotationManagedBy: api.ManagedByGitOps, "ai.aenix.io/mlflow-model": v.Name, "ai.aenix.io/mlflow-version": v.Version, "ai.aenix.io/mlflow-run": v.RunID,
	}}, Spec: api.ModelSpec{Type: api.ModelTypeModel, Source: api.ModelSource{OCI: &api.OCISource{Reference: ref}}, Format: format, Task: "text-generation", Signing: &api.ModelSigning{Required: true}}}, nil
}

// ApprovalPayload is submitted to AEP only after acquisition has independently
// scanned the candidate. AEP obtains requester from the authenticated session,
// rechecks live Model state and enforces a distinct human approver.
func ApprovalPayload(m *api.Model, organization, tier, justification string) (map[string]any, error) {
	if m == nil || len(validation.IsDNS1123Label(organization)) != 0 || (tier != "prod" && tier != "nonprod") || m.Namespace != "tenant-"+organization+"-"+tier || m.Status.ObservedGeneration != m.Generation || m.Status.Phase != api.ModelReady || !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(m.Status.Digest) || strings.TrimSpace(justification) == "" {
		return nil, errors.New("current scanned Model and matching organization tier required")
	}
	return map[string]any{"operation": "model-approve", "model": "normal", "target": map[string]string{"kind": "AI", "name": m.Name, "environment": tier}, "desired": map[string]any{"digest": m.Status.Digest, "trustRemoteCode": false}, "justification": justification}, nil
}
