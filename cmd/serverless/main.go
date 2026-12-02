// Command serverless runs the RunPod-compatible serverless job API.
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("serverless", flag.ContinueOnError)
	os.Exit(stub.Main("serverless", fs, os.Args[1:]))
}
