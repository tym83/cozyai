// Command workbench-model exports MLflow candidates and reviewed AEP requests.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/registry"
)

func main() {
	if err := execute(os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("workbench-model", flag.ContinueOnError)
	mode := flags.String("mode", "candidate", "Export candidate Model or approval request (candidate|approval)")
	endpoint := flags.String("mlflow", "", "HTTPS MLflow endpoint")
	name := flags.String("registered-model", "", "MLflow registered model name")
	version := flags.String("model-version", "", "Explicit MLflow numeric version")
	namespace := flags.String("namespace", "", "Model namespace")
	target := flags.String("name", "", "Model object name")
	scanned := flags.String("scanned-model", "", "JSON file from kubectl get model -o json; approval mode only")
	org := flags.String("organization", "", "AEP organization slug; approval mode only")
	tier := flags.String("tier", "", "AEP organization tier (prod|nonprod); approval mode only")
	justification := flags.String("justification", "", "Human justification; approval mode only")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("workbench-model: parse: %w", err)
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	var result any
	switch *mode {
	case "candidate":
		if *scanned != "" || *org != "" || *tier != "" || *justification != "" {
			return errors.New("approval arguments require --mode=approval")
		}
		c := registry.Client{BaseURL: *endpoint, Token: os.Getenv("MLFLOW_TRACKING_TOKEN")}
		v, err := c.Get(context.Background(), *name, *version)
		if err != nil {
			return fmt.Errorf("workbench-model: get: %w", err)
		}
		result, err = registry.Candidate(v, *namespace, *target)
		if err != nil {
			return fmt.Errorf("workbench-model: candidate: %w", err)
		}
	case "approval":
		if *endpoint != "" || *name != "" || *version != "" || *namespace != "" || *target != "" {
			return errors.New("candidate arguments cannot override scanned approval identity")
		}
		m, err := readScannedModel(*scanned)
		if err != nil {
			return err
		}
		result, err = registry.ApprovalPayload(m, *org, *tier, *justification)
		if err != nil {
			return fmt.Errorf("workbench-model: approval payload: %w", err)
		}
	default:
		return errors.New("mode must be candidate or approval")
	}
	enc := json.NewEncoder(output)
	enc.SetIndent("", "  ")
	if operationErr := enc.Encode(result); operationErr != nil {
		return fmt.Errorf("workbench-model: encode: %w", operationErr)
	}
	return nil
}

func readScannedModel(path string) (*api.Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("scanned Model JSON file is required")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return nil, errors.New("invalid scanned Model file size")
	}
	var model api.Model
	if json.Unmarshal(b, &model) != nil || model.Kind != "Model" || model.APIVersion != api.GroupVersion.String() || model.Name == "" || model.UID == "" || model.Generation < 1 {
		return nil, errors.New("a persisted ai.aenix.io Model JSON object is required")
	}
	return &model, nil
}
