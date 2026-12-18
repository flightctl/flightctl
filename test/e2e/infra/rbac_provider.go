// Package infra provides testcontainers-based infrastructure for E2E tests.
package infra

import (
	"context"
	"fmt"
)

// Permission defines access to resources.
// K8s uses Resources, Verbs, and ApiGroup to build PolicyRules (ApiGroup "" is core API).
// PAM ignores this (permissions are implicit based on role name).
type Permission struct {
	Resources []string
	Verbs     []string
	ApiGroup  string // K8s: CoreAPIGroup for core (e.g. secrets), "" defaults to flightctl.io; PAM ignores
}

// CoreAPIGroup is the sentinel for Kubernetes core API group (e.g. secrets). Use in Permission.ApiGroup.
const CoreAPIGroup = "core"

// OrgLabelKey is the namespace/project label key for the Flight Control release (K8s: io.flightctl/instance=<releaseName>).
const OrgLabelKey = "io.flightctl/instance"

// RoleSpec defines a role with permissions.
type RoleSpec struct {
	Name        string
	Namespace   string // empty for cluster-scoped
	Permissions []Permission
}

// RoleBindingSpec binds a subject (user or service account) to a role.
type RoleBindingSpec struct {
	Name      string
	Namespace string // empty for cluster-scoped
	RoleName  string
	// RoleKind: "Role" (default) or "ClusterRole" for cluster-scoped roles
	// referenced from a namespaced binding.
	RoleKind string
	Subject   string // user name or service account name
	// SubjectKind: "User" (default) or "ServiceAccount"
	SubjectKind string
	// SubjectNamespace: required when SubjectKind is ServiceAccount (namespace of the SA)
	SubjectNamespace string
}

// RoleBindingSubject describes one subject of a role binding.
type RoleBindingSubject struct {
	Kind      string // User, Group, or ServiceAccount
	Name      string
	Namespace string // set for ServiceAccount subjects
}

// RoleBindingInfo describes an existing role binding for inspection.
type RoleBindingInfo struct {
	Name      string
	Namespace string
	RoleName  string
	Subjects  []RoleBindingSubject
}

// RolePolicyRule describes one rule of a role's policy.
type RolePolicyRule struct {
	APIGroups     []string
	Resources     []string
	ResourceNames []string
	Verbs         []string
}

// RBACProvider abstracts RBAC operations for different environments.
// K8s implementations use the RBAC API, PAM implementations use Linux groups.
type RBACProvider interface {
	// CreateRole creates a role.
	// K8s: creates rbacv1.Role in namespace
	// PAM: creates group "<namespace>.<name>" if namespace provided, else "<name>"
	CreateRole(ctx context.Context, spec *RoleSpec) error

	// UpdateRole updates a role.
	// K8s: updates rbacv1.Role
	// PAM: no-op (groups don't have permissions)
	UpdateRole(ctx context.Context, spec *RoleSpec) error

	// DeleteRole deletes a role.
	// K8s: deletes rbacv1.Role
	// PAM: deletes group "<namespace>.<name>" or "<name>"
	DeleteRole(ctx context.Context, namespace, name string) error

	// CreateRoleBinding binds a user to a role.
	// K8s: creates rbacv1.RoleBinding
	// PAM: adds user to group via usermod -aG
	CreateRoleBinding(ctx context.Context, spec *RoleBindingSpec) error

	// DeleteRoleBinding removes a user from a role.
	// K8s: deletes rbacv1.RoleBinding
	// PAM: removes user from group via gpasswd -d
	DeleteRoleBinding(ctx context.Context, namespace, name string) error

	// CreateClusterRole creates a cluster-scoped role.
	// K8s: creates rbacv1.ClusterRole
	// PAM: creates group "<name>" (no namespace prefix)
	CreateClusterRole(ctx context.Context, spec *RoleSpec) error

	// UpdateClusterRole updates a cluster-scoped role.
	// K8s: updates rbacv1.ClusterRole
	// PAM: no-op (groups don't have permissions)
	UpdateClusterRole(ctx context.Context, spec *RoleSpec) error

	// DeleteClusterRole deletes a cluster-scoped role.
	// K8s: deletes rbacv1.ClusterRole
	// PAM: deletes group "<name>"
	DeleteClusterRole(ctx context.Context, name string) error

	// CreateClusterRoleBinding binds a user to a cluster role.
	// K8s: creates rbacv1.ClusterRoleBinding
	// PAM: adds user to group via usermod -aG
	CreateClusterRoleBinding(ctx context.Context, spec *RoleBindingSpec) error

	// DeleteClusterRoleBinding removes a user from a cluster role.
	// K8s: deletes rbacv1.ClusterRoleBinding
	// PAM: removes user from group via gpasswd -d
	DeleteClusterRoleBinding(ctx context.Context, name string) error

	// CreateOrganization creates an organization (K8s: namespace with release label; PAM: org-<name> group).
	CreateOrganization(ctx context.Context, name string) error

	// AddUserToOrg grants the user access to the organization (K8s: view RoleBinding in namespace; PAM: add user to org-<name> group).
	AddUserToOrg(ctx context.Context, orgName, userName string) error

	// DeleteOrganization deletes an organization (K8s: namespace; PAM: org-<name> group).
	DeleteOrganization(ctx context.Context, name string) error

	// GetRolePolicyRules reads a role's policy rules.
	// K8s: reads rbacv1.Role. PAM: returns ErrRBACRulesNotSupported (groups carry no permissions).
	GetRolePolicyRules(ctx context.Context, namespace, name string) ([]RolePolicyRule, error)

	// ListRoleBindings lists the role bindings in a namespace.
	// K8s: lists rbacv1.RoleBinding. PAM: returns ErrRBACRulesNotSupported.
	ListRoleBindings(ctx context.Context, namespace string) ([]RoleBindingInfo, error)
}

// ErrRBACRulesNotSupported is returned when the environment cannot represent role rules (e.g. quadlet PAM).
var ErrRBACRulesNotSupported = fmt.Errorf("role rules not supported in this environment")
