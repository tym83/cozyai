// Command sandbox-api runs the agent sandbox API.
// See docs/contracts.md for its responsibilities and interfaces.
package main

import (
	"flag"
	"os"

	"github.com/tym83/cozyai/internal/stub"
)

func main() {
	fs := flag.NewFlagSet("sandbox-api", flag.ContinueOnError)
	os.Exit(stub.Main("sandbox-api", fs, os.Args[1:]))
}
