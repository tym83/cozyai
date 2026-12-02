// Command gateway runs the OpenAI-compatible model gateway.
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	os.Exit(stub.Main("gateway", fs, os.Args[1:]))
}
