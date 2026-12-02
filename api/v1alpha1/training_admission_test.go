package v1alpha1_test

import (
	"strings"
	"testing"
)

func TestTrainingAdmission(t *testing.T) {
	task := func() M {
		return M{"image": "registry/train@" + digest, "configMap": "train", "method": "lora", "nodes": 2, "gpu": M{"class": "h100", "count": 2}, "checkpoint": M{"endpoint": "https://s3.example", "bucket": "checkpoints", "secret": "s3"}}
	}
	a := loadAdmission(t, "aitrainingjobs")
	for _, tc := range []struct {
		name string
		mut  func(M)
		bad  bool
	}{{"valid", func(M) {}, false}, {"zero nodes", func(m M) { m["nodes"] = 0 }, true}, {"mutable image", func(m M) { m["image"] = "image:latest" }, true}, {"http checkpoint", func(m M) { m["checkpoint"].(M)["endpoint"] = "http://s3" }, true}, {"bad method", func(m M) { m["method"] = "arbitrary" }, true}} {
		t.Run(tc.name, func(t *testing.T) {
			v := task()
			tc.mut(v)
			errs := a.admit(t, object("AITrainingJob", M{"task": v}), nil)
			if (len(errs) > 0) != tc.bad {
				t.Fatal(errs)
			}
		})
	}
	old := object("AITrainingJob", M{"task": task()})
	v := task()
	v["nodes"] = 3
	if errs := a.admit(t, object("AITrainingJob", M{"task": v}), old); len(errs) == 0 {
		t.Fatal("task changed")
	}
	if errs := a.admit(t, object("AITrainingJob", M{"task": task(), "suspended": true}), old); len(errs) > 0 {
		t.Fatal(errs)
	}
}
func TestNIMAdmission(t *testing.T) {
	a := loadAdmission(t, "inferenceendpoints")
	valid := func() M {
		return endpointSpec(func(s M) {
			s["backend"] = "nim"
			s["nim"] = M{"image": "nvcr.io/nim@" + digest, "profile": strings.Repeat("a", 64), "ngcSecretRef": M{"name": "ngc", "key": "token"}, "imagePullSecret": "pull"}
		})
	}
	if errs := a.admit(t, object("InferenceEndpoint", valid()), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, mut := range []func(M){func(s M) { delete(s, "nim") }, func(s M) { s["backend"] = "vllm" }, func(s M) { s["nim"].(M)["profile"] = "auto" }, func(s M) { delete(s, "gpu"); s["cpu"] = M{} }} {
		s := valid()
		mut(s)
		if errs := a.admit(t, object("InferenceEndpoint", s), nil); len(errs) == 0 {
			t.Fatal("invalid NIM admitted")
		}
	}
}
func TestSharingAdmission(t *testing.T) {
	a := loadAdmission(t, "gpuclasses")
	for _, tc := range []struct {
		mode, profile, resource string
		replicas                int
		bad                     bool
	}{{"mig", "1g.10gb", "nvidia.com/mig-1g.10gb", 0, false}, {"mig", "1g.10gb", "nvidia.com/gpu", 0, true}, {"time-slicing", "", "nvidia.com/gpu.shared", 4, false}, {"time-slicing", "", "nvidia.com/gpu", 4, true}, {"time-slicing", "", "nvidia.com/gpu.shared", 1, true}, {"passthrough", "", "nvidia.com/gpu", 4, true}} {
		s := M{"vendor": "nvidia", "model": "A100", "mode": tc.mode, "source": M{"devicePlugin": M{"resourceName": tc.resource}}}
		if tc.profile != "" {
			s["profile"] = tc.profile
		}
		if tc.replicas > 0 {
			s["sharingReplicas"] = tc.replicas
		}
		o := object("GPUClass", s)
		delete(o["metadata"].(M), "namespace")
		errs := a.admit(t, o, nil)
		if (len(errs) > 0) != tc.bad {
			t.Fatalf("%+v: %v", tc, errs)
		}
	}
}
