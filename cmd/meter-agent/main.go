// Command meter-agent runs the metering agent in workload clusters (finalizer ai.aenix.io/meter).
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("meter-agent", flag.ContinueOnError)
	os.Exit(stub.Main("meter-agent", fs, os.Args[1:]))
}
