package main

import (
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
)

func TestControllerLeaseCacheScope(t *testing.T) {
	opts := controllerCache("platform-test")
	if len(opts.DefaultNamespaces) != 0 {
		t.Fatal("tenant CR watches must remain cluster-wide")
	}
	if len(opts.ByObject) != 1 {
		t.Fatal("expected one scoped informer")
	}
	for obj, conf := range opts.ByObject {
		if _, ok := obj.(*coordinationv1.Lease); !ok {
			t.Fatal("only activation leases must be namespace-scoped")
		}
		if len(conf.Namespaces) != 1 {
			t.Fatal("lease watch must have exactly one namespace")
		}
		if _, ok := conf.Namespaces["platform-test"]; !ok {
			t.Fatal("lease watch does not match chart Role namespace")
		}
	}
}
