// Package k8s provides Kubernetes-specific implementations of the infra providers.
package k8s

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/sirupsen/logrus"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// flightctlAPIGroup is the API group for FlightCtl resources.
	flightctlAPIGroup = "flightctl.io"
	// rbacAPIGroup is the API group for RBAC resources.
	rbacAPIGroup = "rbac.authorization.k8s.io"
)

// RBACProvider implements infra.RBACProvider for Kubernetes environments.
type RBACProvider struct {
	client      kubernetes.Interface
	releaseName string // external namespace / release name for io.flightctl/instance label
}

// NewRBACProvider creates a new K8s RBACProvider.
// releaseName is the external namespace (e.g. from InfraProvider.GetExternalNamespace()) used for CreateOrganization labels; may be empty.
// If client is nil, it will be created from the default kubeconfig.
func NewRBACProvider(client kubernetes.Interface, releaseName string) (*RBACProvider, error) {
	if client == nil {
		var err error
		kubeconfig := os.Getenv("KUBECONFIG")
		if kubeconfig == "" {
			var home string
			home, err = os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("failed to get home directory: %w", err)
			}
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
		var config *rest.Config
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("failed to build kubeconfig: %w", err)
		}
		client, err = kubernetes.NewForConfig(config)
		if err != nil {
			return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
		}
	}
	return &RBACProvider{client: client, releaseName: releaseName}, nil
}

// CreateRole creates a Role in the specified namespace.
func (p *RBACProvider) CreateRole(ctx context.Context, spec *infra.RoleSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}
	if spec.Namespace == "" {
		return errors.New("namespace cannot be empty for Role")
	}

	role := p.buildRole(spec)
	_, err := p.client.RbacV1().Roles(spec.Namespace).Create(ctx, role, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create role %s in namespace %s: %w", spec.Name, spec.Namespace, err)
	}

	logrus.Infof("K8s RBAC: created role %s in namespace %s", spec.Name, spec.Namespace)
	return nil
}

// UpdateRole updates a Role in the specified namespace.
func (p *RBACProvider) UpdateRole(ctx context.Context, spec *infra.RoleSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}
	if spec.Namespace == "" {
		return errors.New("namespace cannot be empty for Role")
	}

	role := p.buildRole(spec)
	_, err := p.client.RbacV1().Roles(spec.Namespace).Update(ctx, role, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update role %s in namespace %s: %w", spec.Name, spec.Namespace, err)
	}

	logrus.Infof("K8s RBAC: updated role %s in namespace %s", spec.Name, spec.Namespace)
	return nil
}

// DeleteRole deletes a Role from the specified namespace.
func (p *RBACProvider) DeleteRole(ctx context.Context, namespace, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if namespace == "" {
		return errors.New("namespace cannot be empty")
	}
	if name == "" {
		return errors.New("role name cannot be empty")
	}

	err := p.client.RbacV1().Roles(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete role %s in namespace %s: %w", name, namespace, err)
	}

	logrus.Infof("K8s RBAC: deleted role %s in namespace %s", name, namespace)
	return nil
}

// CreateClusterRole creates a ClusterRole.
func (p *RBACProvider) CreateClusterRole(ctx context.Context, spec *infra.RoleSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}

	clusterRole := p.buildClusterRole(spec)
	_, err := p.client.RbacV1().ClusterRoles().Create(ctx, clusterRole, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create clusterRole %s: %w", spec.Name, err)
	}

	logrus.Infof("K8s RBAC: created clusterRole %s", spec.Name)
	return nil
}

// UpdateClusterRole updates a ClusterRole.
func (p *RBACProvider) UpdateClusterRole(ctx context.Context, spec *infra.RoleSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}

	clusterRole := p.buildClusterRole(spec)
	_, err := p.client.RbacV1().ClusterRoles().Update(ctx, clusterRole, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update clusterRole %s: %w", spec.Name, err)
	}

	logrus.Infof("K8s RBAC: updated clusterRole %s", spec.Name)
	return nil
}

// DeleteClusterRole deletes a ClusterRole.
func (p *RBACProvider) DeleteClusterRole(ctx context.Context, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if name == "" {
		return errors.New("clusterRole name cannot be empty")
	}

	err := p.client.RbacV1().ClusterRoles().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete clusterRole %s: %w", name, err)
	}

	logrus.Infof("K8s RBAC: deleted clusterRole %s", name)
	return nil
}

// CreateRoleBinding creates a RoleBinding in the specified namespace.
func (p *RBACProvider) CreateRoleBinding(ctx context.Context, spec *infra.RoleBindingSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}
	if spec.Namespace == "" {
		return errors.New("namespace cannot be empty for RoleBinding")
	}

	binding := p.buildRoleBinding(spec)
	_, err := p.client.RbacV1().RoleBindings(spec.Namespace).Create(ctx, binding, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create roleBinding %s in namespace %s: %w", spec.Name, spec.Namespace, err)
	}

	logrus.Infof("K8s RBAC: created roleBinding %s in namespace %s", spec.Name, spec.Namespace)
	return nil
}

// DeleteRoleBinding deletes a RoleBinding from the specified namespace.
func (p *RBACProvider) DeleteRoleBinding(ctx context.Context, namespace, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if namespace == "" {
		return errors.New("namespace cannot be empty")
	}
	if name == "" {
		return errors.New("roleBinding name cannot be empty")
	}

	err := p.client.RbacV1().RoleBindings(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete roleBinding %s in namespace %s: %w", name, namespace, err)
	}

	logrus.Infof("K8s RBAC: deleted roleBinding %s in namespace %s", name, namespace)
	return nil
}

// CreateClusterRoleBinding creates a ClusterRoleBinding.
func (p *RBACProvider) CreateClusterRoleBinding(ctx context.Context, spec *infra.RoleBindingSpec) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if spec == nil {
		return errors.New("spec cannot be nil")
	}

	binding := p.buildClusterRoleBinding(spec)
	_, err := p.client.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create clusterRoleBinding %s: %w", spec.Name, err)
	}

	logrus.Infof("K8s RBAC: created clusterRoleBinding %s", spec.Name)
	return nil
}

// DeleteClusterRoleBinding deletes a ClusterRoleBinding.
func (p *RBACProvider) DeleteClusterRoleBinding(ctx context.Context, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if name == "" {
		return errors.New("clusterRoleBinding name cannot be empty")
	}

	err := p.client.RbacV1().ClusterRoleBindings().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete clusterRoleBinding %s: %w", name, err)
	}

	logrus.Infof("K8s RBAC: deleted clusterRoleBinding %s", name)
	return nil
}

// CreateOrganization creates a namespace with the release label so the API treats it as an organization.
func (p *RBACProvider) CreateOrganization(ctx context.Context, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if name == "" {
		return errors.New("organization name cannot be empty")
	}
	labels := map[string]string{}
	if p.releaseName != "" {
		labels[infra.OrgLabelKey] = p.releaseName
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}
	_, err := p.client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create organization (namespace) %s: %w", name, err)
	}
	logrus.Infof("K8s RBAC: created organization %s", name)
	return nil
}

// AddUserToOrg grants the user access to the organization by binding them to the built-in view ClusterRole in that namespace.
func (p *RBACProvider) AddUserToOrg(ctx context.Context, orgName, userName string) error {
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "view-role-binding",
			Namespace: orgName,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacAPIGroup,
			Kind:     "ClusterRole",
			Name:     "view",
		},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacAPIGroup, Name: userName}},
	}
	_, err := p.client.RbacV1().RoleBindings(orgName).Create(ctx, rb, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create view role binding in namespace %s: %w", orgName, err)
	}
	logrus.Infof("K8s RBAC: added user %s to org %s (view role binding)", userName, orgName)
	return nil
}

// DeleteOrganization deletes the namespace (organization).
func (p *RBACProvider) DeleteOrganization(ctx context.Context, name string) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if name == "" {
		return errors.New("organization name cannot be empty")
	}
	err := p.client.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete organization (namespace) %s: %w", name, err)
	}
	logrus.Infof("K8s RBAC: deleted organization %s", name)
	return nil
}

// GetClient returns the underlying Kubernetes client.
// This is useful for tests that need direct access.
func (p *RBACProvider) GetClient() kubernetes.Interface {
	return p.client
}

// GetRolePolicyRules reads a role's policy rules.
func (p *RBACProvider) GetRolePolicyRules(ctx context.Context, namespace, name string) ([]infra.RolePolicyRule, error) {
	if ctx == nil {
		return nil, errors.New("context cannot be nil")
	}
	if namespace == "" {
		return nil, errors.New("namespace cannot be empty")
	}
	if name == "" {
		return nil, errors.New("role name cannot be empty")
	}
	role, err := p.client.RbacV1().Roles(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get role %s/%s: %w", namespace, name, err)
	}
	rules := make([]infra.RolePolicyRule, 0, len(role.Rules))
	for _, rule := range role.Rules {
		rules = append(rules, infra.RolePolicyRule{
			APIGroups:     rule.APIGroups,
			Resources:     rule.Resources,
			Verbs:         rule.Verbs,
			ResourceNames: rule.ResourceNames,
		})
	}
	return rules, nil
}

// ListRoleBindings lists the role bindings in a namespace.
func (p *RBACProvider) ListRoleBindings(ctx context.Context, namespace string) ([]infra.RoleBindingInfo, error) {
	if ctx == nil {
		return nil, errors.New("context cannot be nil")
	}
	if namespace == "" {
		return nil, errors.New("namespace cannot be empty")
	}
	list, err := p.client.RbacV1().RoleBindings(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list role bindings in namespace %s: %w", namespace, err)
	}
	bindings := make([]infra.RoleBindingInfo, 0, len(list.Items))
	for _, rb := range list.Items {
		info := infra.RoleBindingInfo{
			Name:      rb.Name,
			Namespace: rb.Namespace,
			RoleName:  rb.RoleRef.Name,
			Subjects:  make([]infra.RoleBindingSubject, 0, len(rb.Subjects)),
		}
		for _, subject := range rb.Subjects {
			info.Subjects = append(info.Subjects, infra.RoleBindingSubject{
				Kind:      subject.Kind,
				Name:      subject.Name,
				Namespace: subject.Namespace,
			})
		}
		bindings = append(bindings, info)
	}
	return bindings, nil
}

// buildRole converts RoleSpec to rbacv1.Role.
func (p *RBACProvider) buildRole(spec *infra.RoleSpec) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spec.Name,
			Namespace: spec.Namespace,
		},
		Rules: p.buildPolicyRules(spec.Permissions),
	}
}

// buildClusterRole converts RoleSpec to rbacv1.ClusterRole.
func (p *RBACProvider) buildClusterRole(spec *infra.RoleSpec) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: spec.Name,
		},
		Rules: p.buildPolicyRules(spec.Permissions),
	}
}

// buildRoleBinding converts RoleBindingSpec to rbacv1.RoleBinding (Role by default;
// set RoleKind to "ClusterRole" to reference a cluster-scoped role from a
// namespaced binding, as AddUserToOrg does for project visibility).
func (p *RBACProvider) buildRoleBinding(spec *infra.RoleBindingSpec) *rbacv1.RoleBinding {
	subject := p.buildSubject(spec)
	roleKind := spec.RoleKind
	if roleKind == "" {
		roleKind = "Role"
	}
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spec.Name,
			Namespace: spec.Namespace,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacAPIGroup,
			Kind:     roleKind,
			Name:     spec.RoleName,
		},
		Subjects: []rbacv1.Subject{subject},
	}
}

// buildClusterRoleBinding converts RoleBindingSpec to rbacv1.ClusterRoleBinding.
func (p *RBACProvider) buildClusterRoleBinding(spec *infra.RoleBindingSpec) *rbacv1.ClusterRoleBinding {
	subject := p.buildSubject(spec)
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: spec.Name,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacAPIGroup,
			Kind:     "ClusterRole",
			Name:     spec.RoleName,
		},
		Subjects: []rbacv1.Subject{subject},
	}
}

func (p *RBACProvider) buildSubject(spec *infra.RoleBindingSpec) rbacv1.Subject {
	if spec.SubjectKind == "ServiceAccount" {
		ns := spec.SubjectNamespace
		if ns == "" {
			ns = spec.Namespace
		}
		return rbacv1.Subject{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      spec.Subject,
			Namespace: ns,
		}
	}
	return rbacv1.Subject{
		Kind: rbacv1.UserKind,
		Name: spec.Subject,
	}
}

// buildPolicyRules converts Permissions to rbacv1.PolicyRule slice.
func (p *RBACProvider) buildPolicyRules(permissions []infra.Permission) []rbacv1.PolicyRule {
	rules := make([]rbacv1.PolicyRule, 0, len(permissions))
	for _, perm := range permissions {
		var apiGroup string
		switch perm.ApiGroup {
		case infra.CoreAPIGroup:
			apiGroup = "" // Kubernetes core API (e.g. secrets)
		case "":
			apiGroup = flightctlAPIGroup
		default:
			apiGroup = perm.ApiGroup
		}
		rules = append(rules, rbacv1.PolicyRule{
			APIGroups: []string{apiGroup},
			Resources: perm.Resources,
			Verbs:     perm.Verbs,
		})
	}
	return rules
}

// CanGetSecret reports whether the given service account is authorized to get
// the named Secret, evaluated through a SubjectAccessReview so wildcards,
// cluster-level bindings, ClusterRoles, and group grants are all accounted
// for. The groups mirror what the API server adds to a real service-account
// token; without them the review would miss grants routed through
// system:serviceaccounts or system:authenticated.
func (p *RBACProvider) CanGetSecret(ctx context.Context, namespace, saNamespace, saName, secretName string) (bool, error) {
	if ctx == nil {
		return false, errors.New("context cannot be nil")
	}
	for name, value := range map[string]string{"namespace": namespace, "service account namespace": saNamespace, "service account name": saName, "secret name": secretName} {
		if strings.TrimSpace(value) == "" {
			return false, fmt.Errorf("CanGetSecret: %s cannot be empty", name)
		}
	}
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: fmt.Sprintf("system:serviceaccount:%s:%s", saNamespace, saName),
			Groups: []string{
				"system:serviceaccounts",
				fmt.Sprintf("system:serviceaccounts:%s", saNamespace),
				"system:authenticated",
			},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      "get",
				Group:     "",
				Resource:  "secrets",
				Name:      secretName,
			},
		},
	}
	resp, err := p.client.AuthorizationV1().SubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("create SubjectAccessReview for %s/%s: %w", saNamespace, saName, err)
	}
	if resp.Status.EvaluationError != "" {
		return false, fmt.Errorf("evaluate SubjectAccessReview for %s/%s: %s", saNamespace, saName, resp.Status.EvaluationError)
	}
	return resp.Status.Allowed, nil
}
