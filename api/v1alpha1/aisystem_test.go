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
