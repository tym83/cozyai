package parser

import (
	"context"
	"errors"

	rbacv1 "k8s.io/api/rbac/v1"
)

func (g AccessGrant) inspectionPlan() (Plan, *rbacv1.ClusterRole, *rbacv1.ClusterRoleBinding, error) {
	p, _, binding, err := g.plan()
	if err != nil {
		return p, nil, nil, err
	}
	metadata := *binding.ObjectMeta.DeepCopy()
	metadata.Name = p.Namespace.Name + "-inspect"
	metadata.Namespace = ""
	role := &rbacv1.ClusterRole{ObjectMeta: metadata, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, ResourceNames: []string{p.Namespace.Name}, Verbs: []string{getVerb}},
		{APIGroups: []string{"node.k8s.io"}, Resources: []string{"runtimeclasses"}, ResourceNames: []string{g.Config.RuntimeClass}, Verbs: []string{getVerb}},
	}}
	scoped := &rbacv1.ClusterRoleBinding{ObjectMeta: *metadata.DeepCopy(), RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: metadata.Name}, Subjects: binding.Subjects}
	return p, role, scoped, nil
}

// GrantInspection permits GET of exactly the allocated namespace and configured
// RuntimeClass. It grants no LIST, namespace mutation or namespaced resources.
// Both RBAC objects are owned by the namespace API UID for garbage collection.
func (g AccessGrant) GrantInspection(ctx context.Context) error {
	p, role, binding, err := g.inspectionPlan()
	if err != nil {
		return err
	}
	if err := g.namespace(ctx, p.Namespace); err != nil {
		return err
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
	return nil
}

// RevokeInspection removes only the current owned inspection binding. It does
// not remove the namespace or affect inspection grants for sibling attempts.
func (g AccessGrant) RevokeInspection(ctx context.Context) error {
	p, _, desired, err := g.inspectionPlan()
	if err != nil {
		return err
	}
	return g.revokeGrant(ctx, p.Namespace, desired)
}
