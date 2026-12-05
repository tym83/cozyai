package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/registry"
)

type mlflowFixture struct {
	Organization    string `json:"organization"`
	Tier            string `json:"tier"`
	Endpoint        string `json:"endpoint"`
	TokenFile       string `json:"token_file"`
	RegisteredModel string `json:"registered_model"`
	Version         string `json:"version"`
	Model           string `json:"model"`
	Phase           string `json:"phase"`
	Requester       string `json:"requester"`
}

func (f mlflowFixture) validate() error {
	if !strings.HasPrefix(f.Organization, "workbench-e2e-") || (f.Tier != "prod" && f.Tier != "nonprod") || !strings.HasPrefix(f.Model, "workbench-e2e-") || (f.Phase != "draft" && f.Phase != "approved") || f.Requester == "" {
		return errors.New("dedicated MLflow fixture, requester and draft/approved phase required")
	}
	return nil
}

// RunMLflow verifies an existing operator-owned fixture through read-only APIs.
// It neither approves a model nor synthesizes a human approval receipt.
func RunMLflow(args []string) error {
	flags := flag.NewFlagSet("workbench-e2e mlflow", flag.ContinueOnError)
	config := flags.String("config", "", "Private MLflow fixture JSON")
	kubeconfig := flags.String("kubeconfig", "", "Explicit management kubeconfig")
	contextName := flags.String("context", "", "Explicit management context")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("MLflow arguments: %w", err)
	}
	if *kubeconfig == "" || *contextName == "" || flags.NArg() != 0 {
		return errors.New("explicit kubeconfig/context required")
	}
	f, err := readMLflowFixture(*config)
	if err != nil {
		return err
	}
	loading := &clientcmd.ClientConfigLoadingRules{ExplicitPath: *kubeconfig}
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, &clientcmd.ConfigOverrides{CurrentContext: *contextName}).ClientConfig()
	if err != nil {
		return errors.New("MLflow fixture kubeconfig unavailable")
	}
	restConfig.Timeout = 15 * time.Second
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		return fmt.Errorf("MLflow fixture scheme: %w", err)
	}
	reader, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return errors.New("MLflow fixture API unavailable")
	}
	token, err := readMLflowToken(f.TokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	version, err := (registry.Client{BaseURL: f.Endpoint, Token: token}).Get(ctx, f.RegisteredModel, f.Version)
	if err != nil {
		return errors.New("MLflow fixture version unavailable")
	}
	if err := verifyMLflowFixture(ctx, reader, f, version, time.Now()); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"scenario": "J4-MLflow-evidence", "phase": f.Phase, "passed": true, "writes": 0, "deadline_seconds": 30}); err != nil {
		return fmt.Errorf("MLflow result: %w", err)
	}
	return nil
}

func readMLflowFixture(path string) (mlflowFixture, error) {
	var f mlflowFixture
	file, err := os.Open(path)
	if err != nil {
		return f, errors.New("MLflow fixture file unavailable")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || len(raw) > 65536 {
		return f, errors.New("invalid MLflow fixture size")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&f); err != nil {
		return f, errors.New("invalid MLflow fixture")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return f, errors.New("trailing MLflow fixture data")
	}
	return f, f.validate()
}

func readMLflowToken(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("MLflow fixture token unavailable")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 8193))
	token := strings.TrimSpace(string(raw))
	if err != nil || len(raw) > 8192 || token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return "", errors.New("invalid MLflow fixture token")
	}
	return token, nil
}

func verifyMLflowFixture(ctx context.Context, reader client.Reader, f mlflowFixture, version registry.Version, now time.Time) error {
	if err := f.validate(); err != nil {
		return err
	}
	if version.Name != f.RegisteredModel || version.Version != f.Version {
		return errors.New("fixture registry version mismatch")
	}
	namespace := "tenant-" + f.Organization + "-" + f.Tier
	candidate, err := registry.Candidate(version, namespace, f.Model)
	if err != nil {
		return errors.New("MLflow version is not a safe immutable candidate")
	}
	var model api.Model
	if err := reader.Get(ctx, client.ObjectKeyFromObject(candidate), &model); err != nil {
		return errors.New("scanned fixture Model unavailable")
	}
	if model.UID == "" || model.Generation < 1 || !model.DeletionTimestamp.IsZero() || model.Spec.Source.OCI == nil || model.Spec.Source.OCI.Reference != candidate.Spec.Source.OCI.Reference || model.Spec.Format != candidate.Spec.Format || model.Spec.Type != candidate.Spec.Type || model.Spec.Task != candidate.Spec.Task || model.Spec.BaseModel != nil || model.Spec.Source.S3 != nil || model.Spec.Source.HuggingFace != nil || model.Spec.Signing == nil || !model.Spec.Signing.Required || model.Spec.TrustRemoteCode {
		return errors.New("fixture Model does not match the signed immutable candidate")
	}
	if model.Status.SignedBy == "" || model.Status.AIBOMURI == "" || model.Status.Scan == nil || model.Status.Scan.Result != "Passed" || model.Status.Scan.HasExecutableCode {
		return errors.New("fixture scan, signature or AI-BOM evidence is missing")
	}
	for key, value := range candidate.Annotations {
		if model.Annotations[key] != value {
			return errors.New("fixture Model provenance mismatch")
		}
	}
	if _, err := registry.ApprovalPayload(&model, f.Organization, f.Tier, "Public acceptance fixture"); err != nil {
		return errors.New("fixture Model is not currently scanned and ready")
	}
	return verifyMLflowApprovals(ctx, reader, f, &model, now)
}
