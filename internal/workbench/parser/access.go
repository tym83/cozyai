package parser

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

const accessName = "ingestion-transfer"

// AccessGrant permits staging only inside one already provisioned parser
// namespace. It is used by trusted namespace provisioning, never by a worker
// holding its own credentials. It cannot grant cluster-scoped access or Secrets.
type AccessGrant struct {
	Client               client.Client
	Config               Config
	NamespaceUID         types.UID
	WorkerServiceAccount string
}

func (g AccessGrant) plan() (Plan, *rbacv1.Role, *rbacv1.RoleBinding, error) {
	p, err := Build(g.Config)
	if err != nil || g.Client == nil || g.NamespaceUID == "" || len(validation.IsDNS1123Subdomain(g.WorkerServiceAccount)) != 0 {
		return Plan{}, nil, nil, errors.New("invalid parser access grant")
	}
	metadata := metav1.ObjectMeta{Name: accessName, Namespace: p.Namespace.Name, Labels: p.Namespace.Labels, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: p.Namespace.Name, UID: g.NamespaceUID}}}
	role := &rbacv1.Role{ObjectMeta: metadata, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{createVerb}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, ResourceNames: []string{"stage", "result"}, Verbs: []string{getVerb, "delete"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec"}, ResourceNames: []string{"stage", "result"}, Verbs: []string{createVerb}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{createVerb}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, ResourceNames: []string{"parse"}, Verbs: []string{getVerb}},
		{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"}, ResourceNames: []string{inputVolumeName, outputVolumeName}, Verbs: []string{getVerb}},
		{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{parserName}, Verbs: []string{getVerb}},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{getVerb, "list"}},
	}}
	binding := &rbacv1.RoleBinding{ObjectMeta: *metadata.DeepCopy(), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: accessName}, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: g.WorkerServiceAccount, Namespace: g.Config.Tenant}}}
	return p, role, binding, nil
}

func (g AccessGrant) namespace(ctx context.Context, desired *corev1.Namespace) error {
	var live corev1.Namespace
	if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return fmt.Errorf("parser access: get namespace: %w", err)
	}
	if live.UID != g.NamespaceUID || !live.DeletionTimestamp.IsZero() || live.Labels[OwnerLabel] != desired.Labels[OwnerLabel] || live.Labels[AttemptLabel] != g.Config.Attempt || live.Labels[api.LabelTenant] != g.Config.Tenant || live.Labels[api.LabelManaged] != labelTrue || live.Labels["pod-security.kubernetes.io/enforce"] != restrictedPolicy {
		return errors.New("parser access namespace identity changed")
	}
	return nil
}

// Grant creates a fixed namespaced Role and binding only after namespace identity
// validation. Existing foreign or modified RBAC is rejected, never overwritten.
// The provisioner must prepare isolation resources before granting worker access.
func (g AccessGrant) Grant(ctx context.Context) error {
	p, role, binding, err := g.plan()
	if err != nil {
		return err
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return err
	}
	if err := validateIsolation(ctx, g.Client, g.Config, p); err != nil {
		return err
	}
	if err := g.ensureRole(ctx, role); err != nil {
		return err
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return err
	}
	if err := g.ensureBinding(ctx, binding); err != nil {
		return errors.Join(err, g.removeBinding(ctx, binding))
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return errors.Join(err, g.removeBinding(ctx, binding))
	}
	return nil
}

func (g AccessGrant) ensureRole(ctx context.Context, desired *rbacv1.Role) error {
	var live rbacv1.Role
	err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		if err := g.Client.Create(ctx, desired.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("parser access: create role: %w", err)
		}
		if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
			return fmt.Errorf("parser access: read role: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("parser access: get role: %w", err)
	}
	if !sameGrantOwner(&live, desired) || !reflect.DeepEqual(live.Rules, desired.Rules) {
		return errors.New("parser access role ownership or permissions changed")
	}
	return nil
}

func (g AccessGrant) ensureBinding(ctx context.Context, desired *rbacv1.RoleBinding) error {
	var live rbacv1.RoleBinding
	err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live)
	if apierrors.IsNotFound(err) {
		created := desired.DeepCopy()
		if err := g.Client.Create(ctx, created); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("parser access: create binding: %w", err)
		}
		desired.UID = created.UID
		desired.ResourceVersion = created.ResourceVersion

		if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
			return fmt.Errorf("parser access: read binding: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("parser access: get binding: %w", err)
	}
	if !sameGrantOwner(&live, desired) || !reflect.DeepEqual(live.RoleRef, desired.RoleRef) || !reflect.DeepEqual(live.Subjects, desired.Subjects) {
		return errors.New("parser access binding ownership or subject changed")
	}
	desired.UID = live.UID
	desired.ResourceVersion = live.ResourceVersion
	return nil
}

func sameGrantOwner(live, desired client.Object) bool {
	return live.GetDeletionTimestamp().IsZero() && live.GetLabels()[OwnerLabel] == desired.GetLabels()[OwnerLabel] && live.GetLabels()[api.LabelManaged] == labelTrue && reflect.DeepEqual(live.GetOwnerReferences(), desired.GetOwnerReferences())
}

// Revoke removes only the verified RoleBinding incarnation, with API UID and
// resource-version preconditions. Namespace data is retained for later cleanup.
func (g AccessGrant) Revoke(ctx context.Context) error {
	p, _, desired, err := g.plan()
	if err != nil {
		return err
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return err
	}
	var live rbacv1.RoleBinding
	if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("parser access: get binding for revocation: %w", err)
	}
	if !sameGrantOwner(&live, desired) || live.UID == "" || live.ResourceVersion == "" {
		return errors.New("parser access binding ownership changed")
	}
	if err := g.Client.Delete(ctx, &live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("parser access: revoke binding: %w", err)
	}
	return nil
}

func (g AccessGrant) removeBinding(ctx context.Context, binding *rbacv1.RoleBinding) error {
	if binding.UID == "" || binding.ResourceVersion == "" {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := g.Client.Delete(cleanup, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("parser access: rollback binding: %w", err)
	}
	return nil
}
