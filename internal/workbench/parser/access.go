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
// holding its own credentials. Grant gives no cluster-scoped access or Secrets;
// GrantInspection separately permits two exact cluster-scoped GET targets.
type AccessGrant struct {
	// Session limits access to a controller-created Pod; no workload writes.
	Session              bool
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
		{APIGroups: []string{""}, Resources: []string{podsResource}, Verbs: []string{createVerb}},
		{APIGroups: []string{""}, Resources: []string{podsResource}, ResourceNames: []string{"stage", "result"}, Verbs: []string{getVerb, "delete"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec"}, ResourceNames: []string{"stage", "result"}, Verbs: []string{createVerb}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{createVerb}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, ResourceNames: []string{"parse"}, Verbs: []string{getVerb}},
		{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"}, ResourceNames: []string{inputVolumeName, outputVolumeName}, Verbs: []string{getVerb}},
		{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{parserName}, Verbs: []string{getVerb}},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{getVerb, "list"}},
	}}
	if g.Session {
		role.Rules = append([]rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{podsResource}, ResourceNames: []string{SessionName}, Verbs: []string{getVerb}},
			{APIGroups: []string{""}, Resources: []string{"pods/exec"}, ResourceNames: []string{SessionName}, Verbs: []string{createVerb}},
		}, role.Rules[5:]...)
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: *metadata.DeepCopy(), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: accessName}, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: g.WorkerServiceAccount, Namespace: g.Config.Tenant}}}
	return p, role, binding, nil
}

func (g AccessGrant) namespace(ctx context.Context, desired *corev1.Namespace) error {
	live, err := g.readNamespace(ctx, desired)
	if err != nil {
		return err
	}
	if live.Labels["pod-security.kubernetes.io/enforce"] != restrictedPolicy {
		return errors.New("parser namespace isolation changed")
	}
	return nil
}

func (g AccessGrant) readNamespace(ctx context.Context, desired *corev1.Namespace) (*corev1.Namespace, error) {
	var live corev1.Namespace
	if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), &live); err != nil {
		return nil, fmt.Errorf("parser access: get namespace: %w", err)
	}
	if live.UID != g.NamespaceUID || !live.DeletionTimestamp.IsZero() || live.Labels[OwnerLabel] != desired.Labels[OwnerLabel] || live.Labels[AttemptLabel] != g.Config.Attempt || live.Labels[api.LabelTenant] != g.Config.Tenant || live.Labels[api.LabelManaged] != labelTrue {
		return nil, errors.New("parser access namespace identity changed")
	}
	return &live, nil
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
	if g.Session {
		if _, err := CheckSession(ctx, g.Client, g.Config, g.NamespaceUID); err != nil {
			return err
		}
	}
	if err := g.ensureRBAC(ctx, role); err != nil {
		return err
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return err
	}
	if err := g.ensureRBAC(ctx, binding); err != nil {
		return errors.Join(err, g.removeGrant(ctx, binding))
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return errors.Join(err, g.removeGrant(ctx, binding))
	}
	if g.Session {
		if _, err := CheckSession(ctx, g.Client, g.Config, g.NamespaceUID); err != nil {
			return errors.Join(err, g.removeGrant(ctx, binding))
		}
	}
	return nil
}

func (g AccessGrant) ensureRBAC(ctx context.Context, desired client.Object) error {
	live, ok := desired.DeepCopyObject().(client.Object)
	if !ok || grantContent(desired) == nil {
		return errors.New("invalid parser RBAC type")
	}
	created, ok := desired.DeepCopyObject().(client.Object)
	if !ok {
		return errors.New("invalid parser RBAC copy")
	}
	err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), live)
	if apierrors.IsNotFound(err) {
		if err := g.Client.Create(ctx, created); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("parser access: create grant: %w", err)
		}
		desired.SetUID(created.GetUID())
		desired.SetResourceVersion(created.GetResourceVersion())
		if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
			return fmt.Errorf("parser access: read grant: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("parser access: get grant: %w", err)
	}
	if !sameGrantOwner(live, desired) || !reflect.DeepEqual(grantContent(live), grantContent(desired)) {
		return errors.New("parser grant ownership or permissions changed")
	}
	desired.SetUID(live.GetUID())
	desired.SetResourceVersion(live.GetResourceVersion())
	return nil
}

type bindingContent struct {
	Ref      rbacv1.RoleRef
	Subjects []rbacv1.Subject
}

func grantContent(object client.Object) any {
	switch value := object.(type) {
	case *rbacv1.Role:
		return value.Rules
	case *rbacv1.ClusterRole:
		return value.Rules
	case *rbacv1.RoleBinding:
		return bindingContent{value.RoleRef, value.Subjects}
	case *rbacv1.ClusterRoleBinding:
		return bindingContent{value.RoleRef, value.Subjects}
	default:
		return nil
	}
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
	return g.revokeGrant(ctx, p.Namespace, desired)
}

func (g AccessGrant) revokeGrant(ctx context.Context, namespace *corev1.Namespace, desired client.Object) error {
	if _, err := g.readNamespace(ctx, namespace); err != nil {
		return err
	}
	live, ok := desired.DeepCopyObject().(client.Object)
	if !ok {
		return errors.New("invalid parser grant type")
	}
	if err := g.Client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("parser access: get grant for revocation: %w", err)
	}
	if !sameGrantOwner(live, desired) || live.GetUID() == "" || live.GetResourceVersion() == "" {
		return errors.New("parser grant ownership changed")
	}
	return g.removeGrant(ctx, live)
}

func (g AccessGrant) removeGrant(ctx context.Context, binding client.Object) error {
	uid, version := binding.GetUID(), binding.GetResourceVersion()
	if uid == "" || version == "" {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := g.Client.Delete(cleanup, binding, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("parser access: revoke grant: %w", err)
	}
	return nil
}
