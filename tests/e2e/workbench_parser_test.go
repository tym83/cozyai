package workbenche2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tym83/cozyai/internal/workload"

	"github.com/tym83/cozyai/internal/workbench/parser"
)

func configFixture() fixtureConfig {
	sum := sha256.Sum256([]byte(fixtureText))
	return fixtureConfig{Parser: parser.Config{Tenant: "tenant-workbench-e2e-parser", KnowledgeUID: "fixture", Attempt: "attempt-one", Image: "registry.example/parser@sha256:" + strings.Repeat("a", 64), RuntimeClass: "gvisor", EncryptedStorageClass: "encrypted", Format: "md", InputSHA256: hex.EncodeToString(sum[:])}, Targets: []destination{{IP: "192.0.2.1", Port: 443}}}
}

func TestStandDriverRejectsUnsafeFixturesBeforeAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*fixtureConfig)
	}{
		{"customer tenant", func(c *fixtureConfig) { c.Parser.Tenant = "tenant-customer" }},
		{"customer document", func(c *fixtureConfig) { c.Parser.InputSHA256 = strings.Repeat("b", 64) }},
		{"no positive baseline", func(c *fixtureConfig) { c.Targets = nil }},
		{"loopback target", func(c *fixtureConfig) { c.Targets[0].IP = "127.0.0.1" }},
		{"mapped target", func(c *fixtureConfig) { c.Targets[0].IP = "::ffff:127.0.0.1" }},
		{"URL target", func(c *fixtureConfig) { c.Targets[0].IP = "https://example.test" }},
		{"invalid port", func(c *fixtureConfig) { c.Targets[0].Port = 0 }},
		{"mutable image", func(c *fixtureConfig) { c.Parser.Image = "image:latest" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := configFixture()
			tc.mutate(&c)
			if validate(c) == nil {
				t.Fatal("unsafe fixture accepted")
			}
		})
	}
	if err := validate(configFixture()); err != nil {
		t.Fatal(err)
	}
}

func TestProbeRetainsSandboxWithoutDocumentMounts(t *testing.T) {
	c := configFixture()
	plan, err := parser.Build(c.Parser)
	if err != nil {
		t.Fatal(err)
	}
	pod := probe(plan, "probe", "pass")
	if len(pod.Spec.Volumes) != 0 || len(pod.Spec.Containers[0].VolumeMounts) != 0 || *pod.Spec.AutomountServiceAccountToken || *pod.Spec.RuntimeClassName != "gvisor" || !*pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("probe weakened isolation")
	}
	if len(plan.Job.Spec.Template.Spec.Volumes) != 3 || len(plan.Job.Spec.Template.Spec.Containers[0].VolumeMounts) != 3 {
		t.Fatal("probe modified parser plan")
	}
}

// These tests simulate Kubernetes completion only; they verify driver failure
// semantics and cleanup, not network enforcement or document parsing itself.
type completingClient struct {
	client.Client
	failPod string
	pods    []string
}

func (c *completingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	switch object := obj.(type) {
	case *corev1.Pod:
		c.pods = append(c.pods, object.Name)
		object.Status.Phase = corev1.PodSucceeded
		if object.Name == c.failPod {
			object.Status.Phase = corev1.PodFailed
		}
		return c.Client.Status().Update(ctx, object)
	case *batchv1.Job:
		object.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		return c.Client.Status().Update(ctx, object)
	}
	return nil
}

func TestStandDriverFailureAndCleanup(t *testing.T) {
	for _, failPod := range []string{"", "baseline", "denied", "baseline-after", "stage", "verify"} {
		t.Run("failure-"+failPod, func(t *testing.T) {
			config := configFixture()
			rt := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gvisor"}, Handler: "runsc"}
			remote := &completingClient{Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rt).WithStatusSubresource(&corev1.Pod{}, &batchv1.Job{}).Build(), failPod: failPod}
			resolver := workload.NewFake()
			resolver.Add(config.Parser.Tenant, workload.KindAppCluster, remote)
			var output bytes.Buffer
			err := exercise(t.Context(), config, resolver, &output)
			if failPod == "" {
				if err != nil || !strings.Contains(output.String(), `"cleanup":"verified"`) || !strings.Contains(output.String(), `"baseline_connections":200`) {
					t.Fatal("successful fixture did not complete", err, output.String())
				}
				if strings.Join(remote.pods, ",") != "baseline,denied,baseline-after,stage,verify" {
					t.Fatal("probe ordering lost", remote.pods)
				}
			} else if err == nil || output.Len() != 0 {
				t.Fatal("failed fixture reported success", failPod, err, output.String())
			}
			var namespaces corev1.NamespaceList
			if err := remote.List(t.Context(), &namespaces); err != nil || len(namespaces.Items) != 0 {
				t.Fatal("fixture namespace leaked", err)
			}
		})
	}
}
