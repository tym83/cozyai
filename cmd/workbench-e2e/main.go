// Command workbench-e2e runs the stand driver implemented in tests/e2e.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	workbenche2e "github.com/tym83/cozyai/tests/e2e"
)

func main() {
	if err := workbenche2e.Run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		scenario := "S2-S4-parser-stand"
		if len(os.Args) > 1 && os.Args[1] == "mlflow" {
			scenario = "J4-MLflow-evidence"
		}
		_, _ = fmt.Fprintf(os.Stderr, "{\"scenario\":%q,\"passed\":false}\n", scenario)
		os.Exit(1)
	}
}
