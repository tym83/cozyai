// Command controller runs model catalog, endpoint, pod, volume, sandbox, APIKey and GPUClass reconcilers and the scaler.
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("controller", flag.ContinueOnError)
	os.Exit(stub.Main("controller", fs, os.Args[1:]))
}
