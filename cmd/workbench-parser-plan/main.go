// Command workbench-parser-plan renders isolated parser resources for review.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/workbench/parser"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("config", "", "Trusted parser attempt JSON file")
	phase := flag.String("phase", "prepare", "Render prepare resources or run Job (prepare|run)")
	flag.Parse()
	f, err := os.Open(*path)
	if err != nil {
		return errors.New("parser configuration file required")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(b) > 65536 {
		return errors.New("invalid parser configuration size")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var config parser.Config
	if err := d.Decode(&config); err != nil {
		return errors.New("invalid parser configuration")
	}
	var trailing any
	if err := d.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("trailing parser configuration")
	}
	plan, err := parser.Build(config)
	if err != nil {
		return fmt.Errorf("workbench-parser-plan: build: %w", err)
	}
	var objects []client.Object
	switch *phase {
	case "prepare":
		objects = append([]client.Object{plan.Namespace}, plan.Prepare...)
	case "run":
		objects = []client.Object{plan.Job}
	default:
		return errors.New("phase must be prepare or run")
	}
	list := corev1.List{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "List"}}
	for _, obj := range objects {
		kinds, _, err := scheme.Scheme.ObjectKinds(obj)
		if err != nil || len(kinds) != 1 {
			return errors.New("cannot resolve parser resource kind")
		}
		obj.GetObjectKind().SetGroupVersionKind(kinds[0])
		list.Items = append(list.Items, runtime.RawExtension{Object: obj})
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	if operationErr := out.Encode(list); operationErr != nil {
		return fmt.Errorf("workbench-parser-plan: encode: %w", operationErr)
	}
	return nil
}
