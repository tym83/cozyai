// Command workbench-model exports an MLflow version as a GitOps Model candidate.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/tym83/cozyai/internal/workbench/registry"
	"os"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	endpoint := flag.String("mlflow", "", "HTTPS MLflow endpoint")
	name := flag.String("registered-model", "", "MLflow registered model name")
	version := flag.String("model-version", "", "Explicit MLflow numeric version")
	namespace := flag.String("namespace", "", "Model namespace")
	target := flag.String("name", "", "Model object name")
	flag.Parse()
	c := registry.Client{BaseURL: *endpoint, Token: os.Getenv("MLFLOW_TRACKING_TOKEN")}
	v, err := c.Get(context.Background(), *name, *version)
	if err != nil {
		return err
	}
	candidate, err := registry.Candidate(v, *namespace, *target)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(candidate)
}
