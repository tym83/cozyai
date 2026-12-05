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
		_, _ = fmt.Fprintln(os.Stderr, `{"scenario":"S2-S4-parser-stand","passed":false}`)
		os.Exit(1)
	}
}
