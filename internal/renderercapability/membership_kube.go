package renderercapability

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/pkg/k8sclient"
	corev1 "k8s.io/api/core/v1"
)

// RoleLabel is the label every renderer workload of the Helm chart already
// carries, and the label its Deployment selector already matches on. Taking
// the inventory from the same label the chart selects on is what makes the
// inventory complete: the chart cannot create a renderer pod that the
// selector would not match.
const RoleLabel = "flightctl.service"

// kubernetesSource enumerates renderer pods across the namespaces a
// deployment can place them in.
//
// Completeness rests on the workload selectors the chart already declares.
// Every renderer Deployment selects on RoleLabel with its own role name, so a
// pod created by the chart carries the label by construction and appears
// here. It also rests on listing every namespace that can hold one: the chart
// keeps the API in the release namespace while the other services may be
// moved to a separate internal namespace, and a namespace nobody lists is a
// blind spot rather than an empty one.
//
// A pod is counted whether or not it is ready: a pod that is pending,
// terminating or in an unknown state may still be an older renderer, and
// counting it keeps the capability off until it is gone.
type kubernetesSource struct {
	client     k8sclient.K8SClient
	namespaces []string
	selector   string
}

// NewKubernetesSource returns a source that lists renderer pods in each of
// namespaces.
func NewKubernetesSource(client k8sclient.K8SClient, namespaces []string) (MembershipSource, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: no Kubernetes client", ErrInventoryUnavailable)
	}
	seen := map[string]struct{}{}
	var ordered []string
	for _, namespace := range namespaces {
		namespace = strings.TrimSpace(namespace)
		if namespace == "" {
			continue
		}
		if _, duplicate := seen[namespace]; duplicate {
			continue
		}
		seen[namespace] = struct{}{}
		ordered = append(ordered, namespace)
	}
	if len(ordered) == 0 {
		return nil, fmt.Errorf("%w: no namespace to list renderer pods in", ErrInventoryUnavailable)
	}
	sort.Strings(ordered)
	return kubernetesSource{
		client:     client,
		namespaces: ordered,
		selector:   rendererSelector(),
	}, nil
}

// rendererSelector matches every renderer role and nothing else, so that
// another workload sharing the namespace is not mistaken for a renderer.
func rendererSelector() string {
	names := make([]string, 0, len(rendererRoles))
	for _, role := range rendererRoles {
		names = append(names, string(role))
	}
	return fmt.Sprintf("%s in (%s)", RoleLabel, strings.Join(names, ","))
}

func (s kubernetesSource) Members(ctx context.Context) ([]Member, error) {
	var members []Member
	// Every namespace has to answer. A partial inventory is reported as
	// unavailable rather than returned, because the namespace that failed is
	// exactly where an unreported renderer would be invisible.
	for _, namespace := range s.namespaces {
		found, err := s.membersIn(ctx, namespace)
		if err != nil {
			return nil, err
		}
		members = append(members, found...)
	}
	return members, nil
}

func (s kubernetesSource) membersIn(ctx context.Context, namespace string) ([]Member, error) {
	// No Limit is set, so the API server answers with the whole matching set
	// in one response and never hands back a continue token to follow. The
	// set is bounded by the number of renderer pods a deployment runs.
	pods, err := s.client.ListPods(ctx, namespace, s.selector)
	if err != nil {
		// An inventory that could not be read is not an empty inventory. The
		// error is surfaced so the capability stays off rather than opening on
		// a failed lookup.
		return nil, fmt.Errorf("%w: listing renderer pods in namespace %s: %w", ErrInventoryUnavailable, namespace, err)
	}
	if pods == nil {
		return nil, fmt.Errorf("%w: no pod list returned for namespace %s", ErrInventoryUnavailable, namespace)
	}
	if pods.Continue != "" {
		// Defensive: a truncated list would be a partial inventory.
		return nil, fmt.Errorf("%w: the renderer pod list for namespace %s was truncated", ErrInventoryUnavailable, namespace)
	}

	members := make([]Member, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		// A pod whose containers have all terminated cannot render anything.
		// Every other phase, including Pending and Unknown, is counted.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		role, err := ParseRole(pod.Labels[RoleLabel])
		if err != nil {
			// The selector should make this unreachable. Treat it as an
			// inventory this code does not understand rather than silently
			// dropping a pod that may be a renderer.
			return nil, fmt.Errorf("%w: pod %s/%s matched the renderer selector but %w",
				ErrInventoryUnavailable, namespace, pod.Name, err)
		}
		members = append(members, Member{Role: role, Instance: KubernetesInstance(namespace, pod.Name)})
	}
	return members, nil
}

// KubernetesInstance is the identity a renderer pod reports under.
//
// The namespace is part of it because a deployment can span namespaces and
// pod names are only unique within one, so a bare name could let a pod in one
// namespace answer for a pod in another.
func KubernetesInstance(namespace, podName string) string {
	return namespace + "/" + podName
}

func (s kubernetesSource) Describe() string {
	return fmt.Sprintf("renderer pods in namespace %s matching %s",
		strings.Join(s.namespaces, ", "), s.selector)
}
