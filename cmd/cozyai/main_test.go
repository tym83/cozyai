package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/ai.aenix.io/v1alpha1":
			fmt.Fprint(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"ai.aenix.io/v1alpha1","resources":[{"name":"gpupods","kind":"GPUPod","namespaced":true,"verbs":["get","list"]}]}`)
		case "/apis/ai.aenix.io/v1alpha1/namespaces/tenant/gpupods/pod":
			fmt.Fprint(w, `{"apiVersion":"ai.aenix.io/v1alpha1","kind":"GPUPod","metadata":{"name":"pod","namespace":"tenant","uid":"secret-uid","resourceVersion":"12"},"spec":{"image":"test"},"status":{"phase":"Running"}}`)
		case "/apis/ai.aenix.io/v1alpha1/namespaces/tenant/gpupods":
			fmt.Fprint(w, `{"apiVersion":"ai.aenix.io/v1alpha1","kind":"GPUPodList","items":[{"apiVersion":"ai.aenix.io/v1alpha1","kind":"GPUPod","metadata":{"name":"b","namespace":"tenant"},"spec":{}},{"apiVersion":"ai.aenix.io/v1alpha1","kind":"GPUPod","metadata":{"name":"a","namespace":"tenant"},"spec":{}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config")
	cfg := fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: test\nclusters:\n- name: test\n  cluster:\n    server: %s\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\n    namespace: tenant\nusers:\n- name: test\n  user: {}\n", server.URL)
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"export", "--kubeconfig", path, "GPUPod", "pod"}, {"export", "--kubeconfig", path, "gpupods"}} {
		out := &bytes.Buffer{}
		if err := run(context.Background(), args, out); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		if strings.Contains(text, "status:") || strings.Contains(text, "uid:") || strings.Contains(text, "resourceVersion:") {
			t.Fatal(text)
		}
		if len(args) == 4 && (!strings.Contains(text, "---") || strings.Index(text, "name: a") > strings.Index(text, "name: b")) {
			t.Fatal(text)
		}
	}
	out := &bytes.Buffer{}
	if err := run(context.Background(), []string{"export", "--kubeconfig", path, "secrets"}, out); err == nil {
		t.Fatal("exported secret")
	}
}
