package v1alpha1_test

import (
	"strings"
	"testing"
)

func TestEnterpriseAdmission(t *testing.T) {
	spec := M{"aisystem": "credit", "endpoint": "ep", "revision": "r1", "digest": digest, "suite": M{"kind": "general", "bucket": "models", "key": "suite.json", "versionID": "v1", "sha256": strings.Repeat("0", 64)}, "gatewayURL": "https://gateway/v1", "credentials": "eval", "bucketEndpoint": "https://s3"}
	a := loadAdmission(t, "evaluations")
	obj := object("Evaluation", spec)
	if errs := a.admit(t, obj, nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	changed := jsonObject(t, obj)
	changed["spec"].(map[string]any)["revision"] = "other"
	if errs := a.admit(t, changed, obj); len(errs) == 0 {
		t.Fatal("mutable evidence admitted")
	}
	bad := jsonObject(t, obj)
	bad["spec"].(map[string]any)["digest"] = "latest"
	if errs := a.admit(t, bad, nil); len(errs) == 0 {
		t.Fatal("unpinned digest admitted")
	}
	a = loadAdmission(t, "aisystems")
	if errs := a.admit(t, object("AISystem", M{"purpose": "credit", "owner": "risk", "role": "deployer", "riskClass": "high"}), nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	if errs := a.admit(t, object("AISystem", M{"purpose": "credit", "owner": "risk", "role": "admin", "riskClass": "high"}), nil); len(errs) == 0 {
		t.Fatal("unknown role admitted")
	}
	a = loadAdmission(t, "evaluationschedules")
	schedule := object("EvaluationSchedule", M{"organization": "bank", "template": spec, "baseline": "baseline", "interval": "1h", "metric": "score", "maxRegressionPercent": 10})
	changedSchedule := jsonObject(t, schedule)
	changedSchedule["spec"].(map[string]any)["template"].(map[string]any)["revision"] = "r2"
	if errs := a.admit(t, changedSchedule, schedule); len(errs) != 0 {
		t.Fatalf("schedule template should be mutable: %v", errs)
	}

	if errs := a.admit(t, object("EvaluationSchedule", M{"organization": "bank", "template": spec, "baseline": "baseline", "interval": "1h", "metric": "score", "maxRegressionPercent": 101}), nil); len(errs) == 0 {
		t.Fatal("invalid threshold admitted")
	}
}

func TestSafetyMonitorAdmission(t *testing.T) {
	a := loadAdmission(t, "evaluationschedules")
	spec := M{"mode": "monitor", "organization": "bank", "interval": "24h", "metric": "failure_rate", "maxRegressionPercent": 0, "template": M{"aisystem": "credit", "endpoint": "ep", "revision": "r1", "digest": digest, "suite": M{"kind": "safety", "engine": "pyrit", "bucket": "models", "key": "suite.json", "versionID": "v1", "sha256": strings.Repeat("0", 64)}, "gatewayURL": "https://gateway/v1", "credentials": "eval", "bucketEndpoint": "https://s3"}}
	if errs := a.admit(t, object("EvaluationSchedule", spec), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, mutate := range []func(M){func(s M) { s["mode"] = "canary" }, func(s M) { s["maxFailurePercent"] = 101 }, func(s M) {
		s["monitoring"] = M{"maxDrift": 0.1, "minQuality": 0.9, "maxFailureRate": 0.01, "maxAgeSeconds": 300}
	}, func(s M) { delete(s["template"].(map[string]any)["suite"].(map[string]any), "engine") }} {
		bad := jsonObject(t, object("EvaluationSchedule", spec))
		mutate(bad["spec"].(map[string]any))
		if len(a.admit(t, bad, nil)) == 0 {
			t.Fatal("invalid monitor admitted", bad)
		}
	}
}

func TestMRMAdmission(t *testing.T) {
	a := loadAdmission(t, "aisystems")
	spec := M{"purpose": "credit", "owner": "risk", "role": "deployer", "riskClass": "high", "modelRisk": M{"tier": 1, "developer": "dev", "validator": "risk", "validationStatus": "Approved", "reportReference": "https://evidence/report", "digest": digest, "validUntil": "2027-01-01T00:00:00Z"}}
	obj := object("AISystem", spec)
	if errs := a.admit(t, obj, nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	tierThree := jsonObject(t, obj)
	tierThree["spec"].(map[string]any)["modelRisk"] = M{"tier": 3, "developer": "dev", "digest": digest}
	if errs := a.admit(t, tierThree, nil); len(errs) != 0 {
		t.Fatalf("tier 3 must not require independent validation metadata: %v", errs)
	}

	for _, tc := range []struct {
		field string
		value any
	}{{"tier", 0}, {"tier", 4}, {"validator", "dev"}, {"validationStatus", "Unknown"}, {"reportReference", "http://insecure"}, {"digest", "latest"}} {
		bad := jsonObject(t, obj)
		bad["spec"].(map[string]any)["modelRisk"].(map[string]any)[tc.field] = tc.value
		if errs := a.admit(t, bad, nil); len(errs) == 0 {
			t.Fatalf("admitted %s=%v", tc.field, tc.value)
		}
	}
}
