// Command meter runs the metering service: interval ingest, pricing, UsagePolicy evaluation, balances and export.
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("meter", flag.ContinueOnError)
	os.Exit(stub.Main("meter", fs, os.Args[1:]))
}
