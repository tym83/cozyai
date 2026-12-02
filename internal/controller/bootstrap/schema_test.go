package bootstrap

import (
	"os"
	"reflect"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func TestPinnedKueueSchemas(t *testing.T) {
	for _, cohort := range []string{"", "shared"} {
		c := config()
		c.Cohort = cohort
		if cohort != "" {
			c.Budgets[0].Hard = 4
		}
		objects, err := Quotas(c, catalog())
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range objects {
			o := obj.(*unstructured.Unstructured)
			path := map[string]string{"ResourceFlavor": "resourceflavors", "ClusterQueue": "clusterqueues", "LocalQueue": "localqueues"}[o.GetKind()]
			if path == "" {
				continue
			}
			t.Run(path+"/"+cohort, func(t *testing.T) {
				b, err := os.ReadFile("testdata/" + path + ".yaml")
				if err != nil {
					t.Fatal(err)
				}
				var crd apiextensionsv1.CustomResourceDefinition
				if err := yaml.Unmarshal(b, &crd); err != nil {
					t.Fatal(err)
				}
				var schema *apiextensionsv1.CustomResourceValidation
				for _, v := range crd.Spec.Versions {
					if v.Name == o.GroupVersionKind().Version && v.Served {
						schema = v.Schema
					}
				}
				if schema == nil {
					t.Fatal("rendered API version is not served")
				}
				var internal apiextensions.CustomResourceValidation
				if err := apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(schema, &internal, nil); err != nil {
					t.Fatal(err)
				}
				structural, err := structuralschema.NewStructural(internal.OpenAPIV3Schema)
				if err != nil {
					t.Fatal(err)
				}
				original := o.DeepCopy().Object
				pruned := runtime.DeepCopyJSON(original)
				pruning.Prune(pruned, structural, true)
				if !reflect.DeepEqual(original, pruned) {
					t.Fatalf("upstream would prune unknown fields: before=%v after=%v", original, pruned)
				}
				defaulting.Default(pruned, structural)
				validator, _, err := apiservervalidation.NewSchemaValidator(internal.OpenAPIV3Schema)
				if err != nil {
					t.Fatal(err)
				}
				if errs := apiservervalidation.ValidateCustomResource(field.NewPath("object"), pruned, validator); len(errs) > 0 {
					t.Fatal(errs)
				}
				cv := cel.NewValidator(structural, true, celconfig.PerCallLimit)
				if cv != nil {
					errs, _ := cv.Validate(t.Context(), field.NewPath("object"), structural, pruned, nil, celconfig.RuntimeCELCostBudget)
					if len(errs) > 0 {
						t.Fatal(errs)
					}
				}
			})
		}
	}
}
