// Command hardening audits rendered YAML or a live namespace JSON snapshot.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/tym83/cozyai/internal/posture"
)

//nolint:forbidigo // Standalone acceptance command communicates audit failure through its process exit status.
func main() {
	var o posture.Options
	flag.BoolVar(&o.PrivateOnly, "private-only", false, "Reject public exposure")
	flag.StringVar(&o.IngressClass, "internal-ingress-class", "", "Allowed private ingress class")
	flag.BoolVar(&o.CorporateCA, "corporate-ca", false, "Require CA injection")
	flag.BoolVar(&o.Proxy, "proxy", false, "Require proxy injection")
	flag.Parse()
	objects, err := posture.Decode(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	report := posture.Audit(objects, o)
	if err = posture.Write(os.Stdout, report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(report.Findings) > 0 {
		os.Exit(1)
	}
}
