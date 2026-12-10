// Command helm-values extracts the exact nested HelmRelease values for render audits.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

//nolint:forbidigo // Standalone acceptance command reports invalid rendered values by exit status.
func main() {
	name := flag.String("name", "", "HelmRelease name")
	flag.Parse()
	decoder := yaml.NewYAMLOrJSONDecoder(os.Stdin, 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if obj.GetKind() != "HelmRelease" || obj.GetName() != *name {
			continue
		}
		values, found, err := unstructured.NestedMap(obj.Object, "spec", "values")
		if err != nil || !found {
			fmt.Fprintln(os.Stderr, "HelmRelease values missing", err)
			os.Exit(1)
		}
		if err := json.NewEncoder(os.Stdout).Encode(values); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "HelmRelease not found:", *name)
	os.Exit(1)
}
