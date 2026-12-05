package parser

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SessionName is the only Pod a broker-mode worker can inspect or exec.
const SessionName = "session"

// SessionPod is created by the controller, never by the ingestion worker. It
// carries no document identity or credentials; private transfers and parsing use
// exec streams. The process, cgroup and API deadline bound abandoned sessions.
func SessionPod(c Config, namespaceUID types.UID) (*corev1.Pod, error) {
	plan, err := Build(c)
	if err != nil || namespaceUID == "" {
		return nil, errors.New("invalid parser session identity")
	}
	spec := plan.Job.Spec.Template.Spec.DeepCopy()
	spec.ActiveDeadlineSeconds = new(int64(300))
	spec.Containers[0].Command = []string{"python", "-c", "import time; time.sleep(300)"}
	spec.Containers[0].Args = nil
	spec.Volumes[0].PersistentVolumeClaim.ReadOnly = false
	spec.Containers[0].VolumeMounts[0].ReadOnly = false
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: SessionName, Namespace: plan.Namespace.Name, Labels: plan.Job.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: plan.Namespace.Name, UID: namespaceUID}}}, Spec: *spec}, nil
}

func ensureSession(ctx context.Context, cl client.Client, c Config, namespaceUID types.UID) error {
	desired, err := SessionPod(c, namespaceUID)
	if err != nil {
		return err
	}
	var live corev1.Pod
	err = cl.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := cl.Create(ctx, desired.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("parser session: create: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("parser session: get: %w", err)
	}
	_, err = CheckSession(ctx, cl, c, namespaceUID)
	return err
}

// CheckSession rejects mutated/foreign Pods before any private exec. Scheduling
// defaults are tolerated; execution, credentials, mounts and lifetime are not.
func CheckSession(ctx context.Context, cl client.Client, c Config, namespaceUID types.UID) (*corev1.Pod, error) {
	desired, err := SessionPod(c, namespaceUID)
	if err != nil {
		return nil, err
	}
	plan, err := Build(c)
	if err != nil {
		return nil, err
	}
	grant := AccessGrant{Client: cl, Config: c, NamespaceUID: namespaceUID}
	if _, err := grant.readNamespace(ctx, plan.Namespace); err != nil {
		return nil, err
	}
	var live corev1.Pod
	if err := cl.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return nil, fmt.Errorf("parser session: inspect: %w", err)
	}
	if live.UID == "" || !sameGrantOwner(&live, desired) || !MatchesSandboxSpec(live.Spec, desired.Spec) || !apiequality.Semantic.DeepEqual(live.Spec.ActiveDeadlineSeconds, desired.Spec.ActiveDeadlineSeconds) || !apiequality.Semantic.DeepEqual(live.Spec.TerminationGracePeriodSeconds, desired.Spec.TerminationGracePeriodSeconds) || live.Status.Phase == corev1.PodFailed || live.Status.Phase == corev1.PodSucceeded {
		return nil, errors.New("parser session identity or isolation changed")
	}
	return &live, nil
}

// MatchesSandboxSpec permits Kubernetes scheduling defaults while rejecting
// changes to the parser execution and isolation boundary.
func MatchesSandboxSpec(got, want corev1.PodSpec) bool {
	if got.HostNetwork || got.HostPID || got.HostIPC || len(got.InitContainers) != 0 || len(got.EphemeralContainers) != 0 || len(got.ImagePullSecrets) != 0 || len(got.Containers) != 1 {
		return false
	}
	if got.ServiceAccountName != want.ServiceAccountName || got.DNSPolicy != want.DNSPolicy || got.RestartPolicy != want.RestartPolicy {
		return false
	}
	for _, pair := range [][2]any{{got.RuntimeClassName, want.RuntimeClassName}, {got.AutomountServiceAccountToken, want.AutomountServiceAccountToken}, {got.EnableServiceLinks, want.EnableServiceLinks}, {got.SecurityContext, want.SecurityContext}, {got.Volumes, want.Volumes}, {got.DNSConfig, want.DNSConfig}} {
		if !apiequality.Semantic.DeepEqual(pair[0], pair[1]) {
			return false
		}
	}
	actual := got.Containers[0].DeepCopy()
	expected := want.Containers[0].DeepCopy()
	actual.ImagePullPolicy = ""
	expected.ImagePullPolicy = ""
	actual.TerminationMessagePath = ""
	expected.TerminationMessagePath = ""
	return apiequality.Semantic.DeepEqual(actual, expected)
}
