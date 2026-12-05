// Command model-artifact creates or verifies manifests without loading model code.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/tym83/cozyai/internal/security"

	"github.com/tym83/cozyai/internal/modelartifact"
	"github.com/tym83/cozyai/internal/telemetry"
)

func main() {
	security.Startup()
	shutdown, telemetryErr := telemetry.Start("model-artifact")
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		os.Exit(1)
	}
	defer shutdown()
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		shutdown()
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("model-artifact", flag.ContinueOnError)
	root := flags.String("root", "/weights", "Directory containing only model files")
	mode := flags.String("mode", "verify", "verify, manifest, or bom")
	manifest := flags.String("manifest", "/metadata/manifest.json", "Manifest outside the model directory")
	digest := flags.String("digest", "", "Controller-approved manifest SHA-256")
	format := flags.String("format", "safetensors", "Declared model weight format")
	trust := flags.Bool("trust-remote-code", false, "Digest-bound approval permits Python files")
	name := flags.String("name", "model", "Model name for BOM")
	license := flags.String("license", "", "SPDX license identifier")
	if err := flags.Parse(args); err != nil {
		return err
	}
	switch *mode {
	case "verify":
		if *digest == "" {
			return fmt.Errorf("approved digest is required")
		}
		f, err := os.Open(*manifest)
		if err != nil {
			return err
		}
		defer f.Close()
		var m modelartifact.Manifest
		decoder := json.NewDecoder(io.LimitReader(f, 16<<20))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&m); err != nil {
			return err
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return fmt.Errorf("trailing manifest data")
		}
		if err := m.ValidatePolicy(*format, *trust); err != nil {
			return err
		}
		return modelartifact.Verify(*root, m, *digest)
	case "manifest", "bom":
		m, err := modelartifact.Build(*root)
		if err != nil {
			return err
		}
		var data []byte
		if *mode == "bom" {
			data, err = m.BOM(*name, *license, nil)
		} else {
			data, err = m.Canonical()
		}
		if err != nil {
			return err
		}
		_, err = out.Write(data)
		return err
	default:
		return fmt.Errorf("unknown mode %q", *mode)
	}
}
