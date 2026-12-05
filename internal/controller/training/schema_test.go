package training

import (
	"compress/gzip"
	"io"
	"os"
	"testing"

	"github.com/tym83/cozyai/internal/controller/core"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	validation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"sigs.k8s.io/yaml"
)

// Validate against the exact upstream Trainer 2.4 API, not a hand-written mock.
func TestUpstreamSchemas(t *testing.T) {
	r, _, _, j := setup(t)
	compute, err := core.ResolveCompute(t.Context(), r.Client, &j.Spec.Task.GPU, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, tj, err := Render(j, j.Namespace, compute)
	if err != nil {
		t.Fatal(err)
	}
	for name, obj := range map[string]map[string]any{"trainjobs": tj.Object, "trainingruntimes": rt.Object} {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open("testdata/" + name + "-v2.4.yaml.gz")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			gz, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			data, err := io.ReadAll(gz)
			if err != nil {
				t.Fatal(err)
			}
			var crd v1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &crd); err != nil {
				t.Fatal(err)
			}
			var internal apiextensions.CustomResourceValidation
			if err := v1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(crd.Spec.Versions[0].Schema, &internal, nil); err != nil {
				t.Fatal(err)
			}
			validator, _, err := validation.NewSchemaValidator(internal.OpenAPIV3Schema)
			if err != nil {
				t.Fatal(err)
			}
			if errs := validation.ValidateCustomResource(nil, obj, validator); len(errs) > 0 {
				t.Fatal(errs)
			}
		})
	}
}
