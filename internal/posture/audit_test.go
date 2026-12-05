package posture

import (
	"strings"
	"testing"
)

const good = `apiVersion: v1
kind: Pod
metadata: {name: test}
spec:
  securityContext:
    runAsNonRoot: true
    seccompProfile: {type: RuntimeDefault}
  containers:
  - name: app
    securityContext:
      readOnlyRootFilesystem: true
      allowPrivilegeEscalation: false
      capabilities: {drop: [ALL]}
`

func TestAudit(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		bad         bool
	}{
		{"good", good, false},
		{"root", strings.Replace(good, "runAsNonRoot: true", "runAsNonRoot: false", 1), true},
		{"writable", strings.Replace(good, "readOnlyRootFilesystem: true", "readOnlyRootFilesystem: false", 1), true},
		{"seccomp", strings.Replace(good, "RuntimeDefault", "Unconfined", 1), true},
		{"caps", strings.Replace(good, "[ALL]", "[NET_RAW]", 1), true},
		{"escalation", strings.Replace(good, "allowPrivilegeEscalation: false", "allowPrivilegeEscalation: true", 1), true},
		{"empty", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ms, e := Decode(strings.NewReader(tt.input))
			if e != nil {
				t.Fatal(e)
			}
			r := Audit(ms, Options{})
			if (len(r.Findings) > 0) != tt.bad {
				t.Fatal(r)
			}
		})
	}
	ms, e := Decode(strings.NewReader(good + "---\nkind: Service\nmetadata: {name: public}\nspec: {type: NodePort}\n"))
	if e != nil {
		t.Fatal(e)
	}
	if len(Audit(ms, Options{PrivateOnly: true}).Findings) != 1 {
		t.Fatal("public service accepted")
	}
}
