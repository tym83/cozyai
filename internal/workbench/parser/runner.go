package parser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/workbench/rag"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
)

// Runner is used by trusted staging/orchestration, not by the parser image.
// It resolves the organization AppCluster with no management-cluster fallback.
type Runner struct{ Resolver workload.ClusterResolver }

func (r Runner) destination(ctx context.Context, c Config) (client.Client, Plan, error) {
	cl, p, err := r.resolve(ctx, c)
	if err != nil {
		return nil, p, err
	}
	var runtime nodev1.RuntimeClass
	if err := cl.Get(ctx, client.ObjectKey{Name: c.RuntimeClass}, &runtime); err != nil {
		return nil, p, err
	}
	if runtime.Handler != "runsc" && runtime.Handler != "kata" && !strings.HasPrefix(runtime.Handler, "kata-") {
		return nil, p, errors.New("parser requires gVisor or Kata runtime handler")
	}
	return cl, p, nil
}

func (r Runner) resolve(ctx context.Context, c Config) (client.Client, Plan, error) {
	p, err := Build(c)
	if err != nil {
		return nil, p, err
	}
	cl, err := r.Resolver.Resolve(ctx, c.Tenant)
	if err != nil {
		return nil, p, fmt.Errorf("runner: resolve: %w", err)
	}
	if cl == nil || cl.Client == nil || cl.Kind != workload.KindAppCluster || cl.TenantNamespace != c.Tenant {
		return nil, p, errors.New("parser requires organization AppCluster")
	}
	return cl.Client, p, nil
}

// Prepare creates only fresh, owned isolation resources. Staging must finish
// writing the dedicated input claim and unmount it before calling Start.
func (r Runner) Prepare(ctx context.Context, c Config) (string, error) {
	cl, p, err := r.destination(ctx, c)
	if err != nil {
		return "", err
	}
	objects := append([]client.Object{p.Namespace}, p.Prepare...)
	missing := make([]client.Object, 0, len(objects))
	for _, obj := range objects {
		current, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return "", errors.New("invalid parser resource type")
		}
		err = cl.Get(ctx, client.ObjectKeyFromObject(obj), current)
		if err == nil && (current.GetLabels()[OwnerLabel] != p.Namespace.Labels[OwnerLabel] || current.GetLabels()[api.LabelManaged] != labelTrue) {
			return "", errors.New("parser resource ownership conflict")
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
		if apierrors.IsNotFound(err) {
			missing = append(missing, obj)
		}
	}
	// Existing provisioned objects require only read permission. Start and
	// transfer boundaries validate their live isolation before using them.
	for _, obj := range missing {
		if err := cl.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", err
		}
	}
	return p.Namespace.Name, nil
}

// Start creates the immutable parser Job after checking live isolation resources.
func (r Runner) Start(ctx context.Context, c Config) (*batchv1.Job, error) {
	cl, p, err := r.destination(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := validateIsolation(ctx, cl, c, p); err != nil {
		return nil, err
	}
	// Attempts are immutable. An existing Job is never overwritten or retried
	// against a reused output claim; the orchestrator observes it or uses a new ID.
	if err := cl.Create(ctx, p.Job); err != nil {
		return nil, err
	}
	return p.Job, nil
}

// ValidateIsolation verifies live runtime, namespace, network, service-account
// and staging-volume boundaries without creating a Job. Transfer callers must
// check these boundaries before delivering or returning document bytes.
func (r Runner) ValidateIsolation(ctx context.Context, c Config) error {
	cl, p, err := r.destination(ctx, c)
	if err != nil {
		return err
	}
	return validateIsolation(ctx, cl, c, p)
}

func validateIsolation(ctx context.Context, cl client.Client, c Config, p Plan) error {
	// Fail closed on isolation drift. NetworkPolicy is additive: a second policy
	// could open egress, so this per-attempt namespace must have exactly our deny.
	var ns corev1.Namespace
	if err := cl.Get(ctx, client.ObjectKeyFromObject(p.Namespace), &ns); err != nil {
		return err
	}
	if ns.Labels[OwnerLabel] != p.Namespace.Labels[OwnerLabel] || ns.Labels["pod-security.kubernetes.io/enforce"] != restrictedPolicy {
		return errors.New("parser namespace isolation changed")
	}
	var policies netv1.NetworkPolicyList
	if err := cl.List(ctx, &policies, client.InNamespace(ns.Name)); err != nil {
		return err
	}
	expectedPolicy, ok := p.Prepare[0].(*netv1.NetworkPolicy)
	if !ok {
		return errors.New("invalid parser isolation plan")
	}
	if len(policies.Items) != 1 || policies.Items[0].Labels[OwnerLabel] != ns.Labels[OwnerLabel] || !reflect.DeepEqual(policies.Items[0].Spec, expectedPolicy.Spec) {
		return errors.New("parser network isolation changed")
	}
	var sa corev1.ServiceAccount
	if err := cl.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: parserName}, &sa); err != nil {
		return err
	}
	if sa.Labels[OwnerLabel] != ns.Labels[OwnerLabel] || sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken || len(sa.Secrets) > 0 || len(sa.ImagePullSecrets) > 0 {
		return errors.New("parser service account changed")
	}
	for _, name := range []string{inputVolumeName, outputVolumeName} {
		var pvc corev1.PersistentVolumeClaim
		if err := cl.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, &pvc); err != nil {
			return err
		}
		if pvc.Labels[OwnerLabel] != ns.Labels[OwnerLabel] || pvc.Labels[AttemptLabel] != c.Attempt || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != c.EncryptedStorageClass || !pvc.DeletionTimestamp.IsZero() {
			return errors.New("parser staging claim changed")
		}
	}
	return nil
}

// Result refuses outputs from incomplete/failed attempts, even if a partial or
// old result file is present. ACLs must be fetched from the source by the caller.
func (r Runner) Result(ctx context.Context, c Config, output io.Reader, acl rag.ACL, now time.Time) (rag.Document, error) {
	cl, p, err := r.destination(ctx, c)
	if err != nil {
		return rag.Document{}, err
	}
	var job batchv1.Job
	if err := cl.Get(ctx, client.ObjectKeyFromObject(p.Job), &job); err != nil {
		return rag.Document{}, err
	}
	if job.Labels[OwnerLabel] != p.Job.Labels[OwnerLabel] || !job.DeletionTimestamp.IsZero() || len(job.Spec.Template.Spec.Containers) != 1 || job.Spec.Template.Spec.Containers[0].Image != c.Image || !reflect.DeepEqual(job.Spec.Template.Spec.Containers[0].Args, p.Job.Spec.Template.Spec.Containers[0].Args) {
		return rag.Document{}, errors.New("parser attempt changed")
	}
	complete := false
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return rag.Document{}, errors.New("parser failed")
		}
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			complete = true
		}
	}
	if !complete {
		return rag.Document{}, errors.New("parser not complete")
	}
	if acl.Tenant != c.Tenant {
		return rag.Document{}, errors.New("parser source tenant mismatch")
	}
	return ReadResult(output, c.Attempt, c.InputSHA256, acl, now)
}

// Cleanup removes only the per-attempt namespace after the trusted orchestrator
// has consumed/discarded the result. No organization namespace is a valid target.
func (r Runner) Cleanup(ctx context.Context, c Config) error {
	cl, p, err := r.resolve(ctx, c)
	if err != nil {
		return err
	}
	var ns corev1.Namespace
	if err := cl.Get(ctx, client.ObjectKeyFromObject(p.Namespace), &ns); err != nil {
		return client.IgnoreNotFound(err)
	}
	if ns.Labels[OwnerLabel] != p.Namespace.Labels[OwnerLabel] || ns.Labels[api.LabelTenant] != c.Tenant || ns.Labels[api.LabelManaged] != labelTrue {
		return errors.New("parser namespace ownership conflict")
	}
	return cl.Delete(ctx, &ns, client.Preconditions{UID: &ns.UID, ResourceVersion: &ns.ResourceVersion})
}
