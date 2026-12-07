package v1alpha1_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

type M = map[string]any

const crdDir = "../../config/crd"

func readCRD(t *testing.T, path string) apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

// TestCRDsValidOnCreate runs every generated CRD through the API server's
// create validation: structural schema, CEL compilation and cost estimates.
func TestCRDsValidOnCreate(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(crdDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 23 {
		t.Fatalf("expected 23 CRDs, found %d", len(paths))
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			crd := readCRD(t, path)
			crd.Status = apiextensionsv1.CustomResourceDefinitionStatus{}
			apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(&crd)
			var internal apiextensions.CustomResourceDefinition
			if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil); err != nil {
				t.Fatal(err)
			}
			for _, err := range validation.ValidateCustomResourceDefinition(t.Context(), &internal) {
				t.Errorf("%v", err)
			}
		})
	}
}

type admission struct {
	structural *structuralschema.Structural
	schema     apiservervalidation.SchemaValidator
	cel        *cel.Validator
}

func loadAdmission(t *testing.T, plural string) *admission {
	t.Helper()
	crd := readCRD(t, filepath.Join(crdDir, "ai.aenix.io_"+plural+".yaml"))
	var internal apiextensions.CustomResourceValidation
	if err := apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(crd.Spec.Versions[0].Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := structuralschema.NewStructural(internal.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := apiservervalidation.NewSchemaValidator(internal.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	return &admission{structural: structural, schema: v, cel: cel.NewValidator(structural, true, celconfig.PerCallLimit)}
}

func jsonObject(t *testing.T, in M) M {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out M
	if err := utiljson.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// admit defaults and validates obj (and old on update) like the API server.
func (a *admission) admit(t *testing.T, obj, old M) field.ErrorList {
	t.Helper()
	obj = jsonObject(t, obj)
	defaulting.Default(obj, a.structural)
	var oldObj any
	if old != nil {
		old = jsonObject(t, old)
		defaulting.Default(old, a.structural)
		oldObj = old
	}
	errs := apiservervalidation.ValidateCustomResource(nil, obj, a.schema)
	celErrs, _ := a.cel.Validate(t.Context(), nil, a.structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

func object(kind string, spec M) M {
	return M{"apiVersion": "ai.aenix.io/v1alpha1", "kind": kind, "metadata": M{"name": "x", "namespace": "tenant-a"}, "spec": spec}
}

const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

func endpointSpec(mut func(M)) M {
	s := M{
		"revisions": []any{M{"name": "a", "model": M{"name": "qwen"}, "weight": 100}},
		"gpu":       M{"class": "h100"},
		"publish":   M{"name": "qwen-0.5b"},
	}
	if mut != nil {
		mut(s)
	}
	return s
}

func TestAdmission(t *testing.T) {
	type tc struct {
		name    string
		plural  string
		obj     M
		old     M
		wantErr string // substring; empty means admitted
	}
	hf := M{"huggingFace": M{"repo": "Qwen/Qwen2.5-0.5B-Instruct", "revision": strings.Repeat("a", 40)}}
	cases := []tc{
		{name: "endpoint ok", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(nil))},
		{name: "endpoint gpu and cpu", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) { s["cpu"] = M{} })), wantErr: "exactly one of gpu or cpu"},
		{name: "endpoint neither gpu nor cpu", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) { delete(s, "gpu") })), wantErr: "exactly one of gpu or cpu"},
		{name: "endpoint weights 90/10", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) {
			s["revisions"] = []any{M{"name": "a", "model": M{"name": "m"}, "weight": 90}, M{"name": "b", "model": M{"name": "m"}, "weight": 10}, M{"name": "shadow", "model": M{"name": "m"}, "weight": 0, "mirror": true}}
		}))},
		{name: "endpoint weights not 100", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) {
			s["revisions"] = []any{M{"name": "a", "model": M{"name": "m"}, "weight": 90}}
		})), wantErr: "sum to 100"},
		{name: "endpoint weighted mirror", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) {
			s["revisions"] = []any{M{"name": "a", "model": M{"name": "m"}, "weight": 100, "mirror": true}}
		})), wantErr: "mirror revision"},
		{name: "endpoint min above max", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) { s["scaling"] = M{"minReplicas": 3, "maxReplicas": 2} })), wantErr: "minReplicas"},
		{name: "endpoint gpu count 3", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) { s["gpu"] = M{"class": "h100", "count": 3} })), wantErr: "Unsupported value"},
		{name: "endpoint bad backend", plural: "inferenceendpoints", obj: object("InferenceEndpoint", endpointSpec(func(s M) { s["backend"] = "ollama" })), wantErr: "Unsupported value"},
		{name: "model ok", plural: "models", obj: object("Model", M{"source": hf})},
		{name: "model branch revision", plural: "models", obj: object("Model", M{"source": M{"huggingFace": M{"repo": "a/b", "revision": "main"}}}), wantErr: "revision"},
		{name: "model two sources", plural: "models", obj: object("Model", M{"source": M{"huggingFace": hf["huggingFace"], "s3": M{"url": "s3://models/x"}}}), wantErr: "exactly one source"},
		{name: "adapter without base", plural: "models", obj: object("Model", M{"type": "lora-adapter", "source": hf}), wantErr: "baseModel"},
		{name: "model source immutable", plural: "models", obj: object("Model", M{"source": M{"s3": M{"url": "s3://models/y"}}}), old: object("Model", M{"source": hf}), wantErr: "immutable"},
		{name: "model signing downgrade", plural: "models", obj: object("Model", M{"source": hf}), old: object("Model", M{"source": hf, "signing": M{"required": true, "identity": "signer", "issuer": "issuer"}}), wantErr: "immutable"},
		{name: "model issuer switch", plural: "models", obj: object("Model", M{"source": hf, "signing": M{"required": true, "identity": "signer", "issuer": "other"}}), old: object("Model", M{"source": hf, "signing": M{"required": true, "identity": "signer", "issuer": "issuer"}}), wantErr: "immutable"},
		{name: "model provenance switch", plural: "models", obj: object("Model", M{"source": hf, "datasets": []any{"new"}}), old: object("Model", M{"source": hf, "datasets": []any{"old"}}), wantErr: "immutable"},
		{name: "model absent false equivalent", plural: "models", obj: object("Model", M{"source": hf, "description": "new"}), old: object("Model", M{"source": hf, "trustRemoteCode": false})},
		{name: "model description mutable", plural: "models", obj: object("Model", M{"source": hf, "description": "new"}), old: object("Model", M{"source": hf})},
		{name: "approval immutable", plural: "modelapprovals", obj: object("ModelApproval", M{"model": M{"name": "m"}, "digest": digest, "approvedBy": "bob"}), old: object("ModelApproval", M{"model": M{"name": "m"}, "digest": digest, "approvedBy": "alice"}), wantErr: "immutable"},
		{name: "serverless ok", plural: "serverlessendpoints", obj: object("ServerlessEndpoint", M{"image": "ghcr.io/x/h@" + digest, "gpu": M{"class": "h100"}})},
		{name: "serverless env both", plural: "serverlessendpoints", obj: object("ServerlessEndpoint", M{"image": "x", "cpu": M{}, "env": []any{M{"name": "A", "value": "1", "secretKeyRef": M{"name": "s", "key": "k"}}}}), wantErr: "exactly one of value or secretKeyRef"},
		{name: "pod template and image", plural: "gpupods", obj: object("GPUPod", M{"template": M{"id": "jupyter"}, "image": "x", "gpu": M{"class": "h100"}}), wantErr: "template or image"},
		{name: "pod ok", plural: "gpupods", obj: object("GPUPod", M{"template": M{"id": "jupyter"}, "gpu": M{"class": "h100", "count": 2}, "ports": []any{M{"port": 8888}}})},
		{name: "volume shrink", plural: "networkvolumes", obj: object("NetworkVolume", M{"size": "10Gi"}), old: object("NetworkVolume", M{"size": "20Gi"}), wantErr: "cannot shrink"},
		{name: "volume grow", plural: "networkvolumes", obj: object("NetworkVolume", M{"size": "30Gi"}), old: object("NetworkVolume", M{"size": "20Gi"})},
		{name: "sandbox ok", plural: "sandboxpools", obj: object("SandboxPool", M{"image": "python:3.13", "warmPool": M{"size": 5}, "egress": M{"allowedDomains": []any{"pypi.org"}}})},
		{name: "policy ok", plural: "usagepolicies", obj: object("UsagePolicy", M{
			"currency": "EUR", "prepaid": true, "creditLimit": "10", "minStartBalance": M{"hours": 1}, "hysteresis": "5.00",
			"thresholds": []any{M{"name": "low", "balanceBelow": "20", "action": "alert"}, M{"name": "zero", "balanceBelow": "0", "action": "suspend"}, M{"name": "budget", "budgetPercent": 100, "action": "block-new"}},
		})},
		{name: "policy float money", plural: "usagepolicies", obj: object("UsagePolicy", M{"currency": "EUR", "creditLimit": "1e3"}), wantErr: "creditLimit"},
		{name: "policy threshold both", plural: "usagepolicies", obj: object("UsagePolicy", M{"currency": "EUR", "thresholds": []any{M{"name": "x", "balanceBelow": "1", "budgetPercent": 50, "action": "alert"}}}), wantErr: "exactly one of balanceBelow or budgetPercent"},
		{name: "apikey ok", plural: "apikeys", obj: object("APIKey", M{"owner": M{"name": "billing-svc"}, "allowedModels": []any{"qwen-0.5b"}, "limits": M{"requestsPerMinute": 60}, "secretTarget": M{"name": "llm-key"}})},
		{name: "apikey external", plural: "apikeys", obj: object("APIKey", M{"owner": M{"name": "svc"}, "externalSecretRef": M{"name": "vault-key", "key": "token"}})},
		{name: "apikey no material source", plural: "apikeys", obj: object("APIKey", M{"owner": M{"name": "svc"}}), wantErr: "exactly one of secretTarget or externalSecretRef"},
		{name: "apikey source switch", plural: "apikeys", obj: object("APIKey", M{"owner": M{"name": "svc"}, "externalSecretRef": M{"name": "v", "key": "k"}}), old: object("APIKey", M{"owner": M{"name": "svc"}, "secretTarget": M{"name": "s"}}), wantErr: "immutable"},
		{name: "policy bad action", plural: "usagepolicies", obj: object("UsagePolicy", M{"currency": "EUR", "thresholds": []any{M{"name": "x", "balanceBelow": "1", "action": "kill"}}}), wantErr: "Unsupported value"},
	}
	rateCard := func(price string) M {
		o := object("RateCard", M{
			"effectiveFrom": "2027-01-01T00:00:00Z", "currency": "USD",
			"gpu":    M{"h100": M{"onDemandPerSecond": price, "interruptiblePerSecond": "0.0004"}},
			"tokens": M{"qwen-0.5b": M{"inputPerMillion": "0.05", "outputPerMillion": "0.10"}},
		})
		delete(o["metadata"].(M), "namespace")
		return o
	}
	cases = append(cases,
		tc{name: "ratecard ok", plural: "ratecards", obj: rateCard("0.000833333333")},
		tc{name: "ratecard immutable", plural: "ratecards", obj: rateCard("0.0009"), old: rateCard("0.000833333333"), wantErr: "immutable"},
		tc{name: "template unpinned image", plural: "gpupodtemplates", obj: M{
			"apiVersion": "ai.aenix.io/v1alpha1", "kind": "GPUPodTemplate", "metadata": M{"name": "jupyter-1"},
			"spec": M{"id": "jupyter", "version": "1", "displayName": "Jupyter", "image": "quay.io/jupyter/pytorch-notebook:latest"},
		}, wantErr: "image"},
		tc{name: "template ok", plural: "gpupodtemplates", obj: M{
			"apiVersion": "ai.aenix.io/v1alpha1", "kind": "GPUPodTemplate", "metadata": M{"name": "jupyter-1"},
			"spec": M{"id": "jupyter", "version": "1", "displayName": "Jupyter", "image": "quay.io/jupyter/pytorch-notebook@" + digest, "ports": []any{M{"port": 8888}}},
		}},
		tc{name: "gpuclass ok", plural: "gpuclasses", obj: M{
			"apiVersion": "ai.aenix.io/v1alpha1", "kind": "GPUClass", "metadata": M{"name": "h100"},
			"spec": M{"vendor": "nvidia", "model": "H100", "mode": "passthrough", "source": M{"devicePlugin": M{"resourceName": "nvidia.com/GH100_H100_SXM5_80GB"}}},
		}},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs := loadAdmission(t, c.plural).admit(t, c.obj, c.old)
			if c.wantErr == "" {
				if len(errs) > 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if !strings.Contains(errs.ToAggregate().Error(), c.wantErr) && len(errs) > 0 {
				t.Fatalf("want error containing %q, got %v", c.wantErr, errs)
			}
			if len(errs) == 0 {
				t.Fatalf("want error containing %q, got none", c.wantErr)
			}
		})
	}
}

func TestOrganizationPolicyAdmission(t *testing.T) {
	admission := loadAdmission(t, "aiorganizationpolicies")
	base := func() M {
		o := object("AIOrganizationPolicy", M{"allowedModels": M{"names": []any{"model"}}, "modelRequirements": M{"maxRiskClass": "limited"}, "contentLogging": "hashed", "guardrails": M{"policy": "bank", "failMode": "closed"}})
		o["metadata"].(M)["name"] = "default"
		return o
	}
	for _, tt := range []struct {
		name   string
		mutate func(M)
		valid  bool
	}{
		{"valid", func(M) {}, true},
		{"singleton", func(o M) { o["metadata"].(M)["name"] = "second" }, false},
		{"logging", func(o M) { o["spec"].(M)["contentLogging"] = "plaintext" }, false},
		{"risk", func(o M) { o["spec"].(M)["modelRequirements"].(M)["maxRiskClass"] = "unacceptable" }, false},
		{"fail mode", func(o M) { o["spec"].(M)["guardrails"].(M)["failMode"] = "ignore" }, false},
		{"classification", func(o M) {
			o["spec"].(M)["externalProviders"] = []any{M{"name": "vendor", "maxDataClassification": "anything"}}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := base()
			tt.mutate(o)
			errs := admission.admit(t, o, nil)
			if (len(errs) == 0) != tt.valid {
				t.Fatal(errs)
			}
		})
	}
}

func TestWorkbenchAdmission(t *testing.T) {
	kb := func() M {
		return M{"aiSystem": "risk", "embeddingModel": "embed", "dimensions": 1024, "groundingModel": "judge", "sources": []any{M{"name": "files", "kind": "s3", "uri": "s3://bank/docs", "credentialsSecretName": "bucket"}}}
	}
	a := loadAdmission(t, "aiknowledgebases")
	if errs := a.admit(t, object("AIKnowledgeBase", kb()), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, field := range []string{"syncSeconds", "groundingThresholdPercent", "dimensions"} {
		s := kb()
		s[field] = 100000
		if errs := a.admit(t, object("AIKnowledgeBase", s), nil); len(errs) == 0 {
			t.Errorf("%s out of bounds accepted", field)
		}
	}
	n := M{"chart": M{"repositoryName": "jupyter", "version": "4.3.1"}, "oidc": M{"issuerURL": "https://id.example/realms/bank", "clientID": "notebooks", "secretName": "oidc", "allowedGroups": []any{"research"}}, "host": "notebooks.example", "tlsSecretName": "tls", "gatewayURL": "https://ai.example/v1", "hubImage": "hub@" + digest, "proxyImage": "proxy@" + digest, "encryptedStorageClass": "encrypted", "profiles": []any{M{"name": "gpu", "image": "notebook@" + digest, "gpu": M{"class": "h100"}}}}
	a = loadAdmission(t, "ainotebooks")
	if errs := a.admit(t, object("AINotebooks", n), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	n["hubImage"] = "hub:latest"
	if errs := a.admit(t, object("AINotebooks", n), nil); len(errs) == 0 {
		t.Fatal("mutable hub image accepted")
	}
}

func TestKnowledgeEmbeddingConfigurationImmutable(t *testing.T) {
	a := loadAdmission(t, "aiknowledgebases")
	base := M{"aiSystem": "risk", "embeddingModel": "embed-v1", "dimensions": 1024, "groundingModel": "judge", "sources": []any{M{"name": "files", "kind": "s3", "uri": "s3://bank/docs", "credentialsSecretName": "bucket"}}}
	old := object("AIKnowledgeBase", base)
	for _, field := range []string{"embeddingModel", "dimensions"} {
		updated := jsonObject(t, old)
		spec := updated["spec"].(map[string]any)
		if field == "dimensions" {
			spec[field] = 2048
		} else {
			spec[field] = "embed-v2"
		}
		if errs := a.admit(t, updated, old); len(errs) == 0 {
			t.Errorf("accepted changed %s", field)
		}
	}
	updated := jsonObject(t, old)
	updated["spec"].(map[string]any)["answerModel"] = "answer-v2"
	if errs := a.admit(t, updated, old); len(errs) != 0 {
		t.Fatal("answer model update blocked", errs)
	}
}
