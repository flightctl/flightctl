package renderercapability

import (
	"context"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func rendererPod(name string, role Role, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{RoleLabel: string(role)},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestKubernetesSourceCountsEveryPodThatCouldStillRender(t *testing.T) {
	tests := []struct {
		name          string
		pods          []corev1.Pod
		wantInstances []string
	}{
		{
			name: "When pods are running it should list them all",
			pods: []corev1.Pod{
				rendererPod("flightctl-api-1", RoleAPI, corev1.PodRunning),
				rendererPod("flightctl-worker-1", RoleWorker, corev1.PodRunning),
			},
			wantInstances: []string{"flightctl/flightctl-api-1", "flightctl/flightctl-worker-1"},
		},
		{
			name: "When a pod is pending it should still be listed",
			// A pending pod may start an older image, so it has to hold the
			// capability off until it has started and reported.
			pods:          []corev1.Pod{rendererPod("flightctl-worker-starting", RoleWorker, corev1.PodPending)},
			wantInstances: []string{"flightctl/flightctl-worker-starting"},
		},
		{
			name:          "When a pod's phase is unknown it should still be listed",
			pods:          []corev1.Pod{rendererPod("flightctl-worker-unknown", RoleWorker, corev1.PodUnknown)},
			wantInstances: []string{"flightctl/flightctl-worker-unknown"},
		},
		{
			name: "When a pod has finished it should not be listed",
			pods: []corev1.Pod{
				rendererPod("flightctl-worker-done", RoleWorker, corev1.PodSucceeded),
				rendererPod("flightctl-worker-dead", RoleWorker, corev1.PodFailed),
				rendererPod("flightctl-worker-live", RoleWorker, corev1.PodRunning),
			},
			wantInstances: []string{"flightctl/flightctl-worker-live"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := k8sclient.NewMockK8SClient(ctrl)
			client.EXPECT().
				ListPods(gomock.Any(), "flightctl", gomock.Any()).
				Return(&corev1.PodList{Items: tt.pods}, nil)

			source, err := NewKubernetesSource(client, []string{"flightctl"})
			require.NoError(t, err)

			members, err := source.Members(context.Background())
			require.NoError(t, err)

			var instances []string
			for _, member := range members {
				instances = append(instances, member.Instance)
			}
			require.ElementsMatch(t, tt.wantInstances, instances)
		})
	}
}

func TestKubernetesSourceSelectsOnTheChartsOwnRendererLabel(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)

	var usedSelector string
	client.EXPECT().
		ListPods(gomock.Any(), "flightctl", gomock.Any()).
		DoAndReturn(func(_ context.Context, _, selector string) (*corev1.PodList, error) {
			usedSelector = selector
			return &corev1.PodList{}, nil
		})

	source, err := NewKubernetesSource(client, []string{"flightctl"})
	require.NoError(t, err)
	_, err = source.Members(context.Background())
	require.NoError(t, err)

	// The selector has to match what the renderer Deployments already select
	// on, or the inventory would not be complete.
	require.Contains(t, usedSelector, RoleLabel)
	for _, role := range RendererRoles() {
		require.Contains(t, usedSelector, string(role))
	}
}

func TestKubernetesSourceReportsAFailedLookupRatherThanAnEmptyInventory(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)
	client.EXPECT().
		ListPods(gomock.Any(), "flightctl", gomock.Any()).
		Return(nil, errors.New("forbidden"))

	source, err := NewKubernetesSource(client, []string{"flightctl"})
	require.NoError(t, err)

	members, err := source.Members(context.Background())
	require.Nil(t, members)
	require.ErrorIs(t, err, ErrInventoryUnavailable)
}

func TestNewKubernetesSourceValidatesItsInputs(t *testing.T) {
	_, err := NewKubernetesSource(nil, []string{"flightctl"})
	require.ErrorIs(t, err, ErrInventoryUnavailable)

	ctrl := gomock.NewController(t)
	_, err = NewKubernetesSource(k8sclient.NewMockK8SClient(ctrl), []string{"  "})
	require.ErrorIs(t, err, ErrInventoryUnavailable)
}

func TestSingleHostSource(t *testing.T) {
	t.Run("When a roster is given it should list one member per role", func(t *testing.T) {
		source, err := NewSingleHostSource([]Role{RoleWorker, RoleAPI, RoleWorker})
		require.NoError(t, err)

		members, err := source.Members(context.Background())
		require.NoError(t, err)
		require.Len(t, members, 2, "a repeated role is one container on one host")
		require.Equal(t, Member{Role: RoleAPI, Instance: "flightctl-api"}, members[0])
		require.Equal(t, Member{Role: RoleWorker, Instance: "flightctl-worker"}, members[1])
	})

	t.Run("When the roster is empty it should refuse rather than satisfy every capability", func(t *testing.T) {
		_, err := NewSingleHostSource(nil)
		require.ErrorIs(t, err, ErrInventoryUnavailable)
	})

	t.Run("When the roster names a non-renderer it should refuse", func(t *testing.T) {
		_, err := NewSingleHostSource([]Role{"flightctl-ui"})
		require.ErrorIs(t, err, ErrInventoryUnavailable)
	})
}

func TestUnknownTopologySourceNeverProducesAnInventory(t *testing.T) {
	source := NewUnknownTopologySource("nothing was configured")
	members, err := source.Members(context.Background())
	require.Nil(t, members)
	require.ErrorIs(t, err, ErrInventoryUnavailable)
	require.Contains(t, err.Error(), "nothing was configured")
}

func TestParseRole(t *testing.T) {
	for _, role := range RendererRoles() {
		parsed, err := ParseRole(string(role))
		require.NoError(t, err)
		require.Equal(t, role, parsed)
	}
	_, err := ParseRole("flightctl-standalone")
	require.Error(t, err, "the standalone binary renders deployment config, not fleet templates")
	_, err = ParseRole("")
	require.Error(t, err)
}

// TestKubernetesSourceSpansEveryNamespaceThatCanHoldARenderer covers the
// deployment that keeps the API in the release namespace while the other
// services run in a separate internal one. A renderer in a namespace nobody
// lists would be a blind spot that makes an incomplete inventory look whole.
func TestKubernetesSourceSpansEveryNamespaceThatCanHoldARenderer(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)
	client.EXPECT().ListPods(gomock.Any(), "release", gomock.Any()).
		Return(&corev1.PodList{Items: []corev1.Pod{
			rendererPod("flightctl-api-1", RoleAPI, corev1.PodRunning),
		}}, nil)
	client.EXPECT().ListPods(gomock.Any(), "internal", gomock.Any()).
		Return(&corev1.PodList{Items: []corev1.Pod{
			rendererPod("flightctl-worker-1", RoleWorker, corev1.PodRunning),
		}}, nil)

	source, err := NewKubernetesSource(client, []string{"release", "internal"})
	require.NoError(t, err)

	members, err := source.Members(context.Background())
	require.NoError(t, err)

	var instances []string
	for _, member := range members {
		instances = append(instances, member.Instance)
	}
	require.ElementsMatch(t, []string{"internal/flightctl-worker-1", "release/flightctl-api-1"}, instances)
}

// TestKubernetesSourceFailsWhenOneNamespaceCannotBeListed keeps a partial
// answer from passing as a complete one.
func TestKubernetesSourceFailsWhenOneNamespaceCannotBeListed(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)
	client.EXPECT().ListPods(gomock.Any(), "internal", gomock.Any()).
		Return(nil, errors.New("forbidden")).AnyTimes()
	client.EXPECT().ListPods(gomock.Any(), "release", gomock.Any()).
		Return(&corev1.PodList{Items: []corev1.Pod{
			rendererPod("flightctl-api-1", RoleAPI, corev1.PodRunning),
		}}, nil).AnyTimes()

	source, err := NewKubernetesSource(client, []string{"release", "internal"})
	require.NoError(t, err)

	members, err := source.Members(context.Background())
	require.Nil(t, members)
	require.ErrorIs(t, err, ErrInventoryUnavailable)
	require.Contains(t, err.Error(), "internal")
}

// TestKubernetesSourceRejectsATruncatedList keeps a paged answer from being
// read as the whole namespace.
func TestKubernetesSourceRejectsATruncatedList(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)
	pods := &corev1.PodList{Items: []corev1.Pod{rendererPod("flightctl-api-1", RoleAPI, corev1.PodRunning)}}
	pods.Continue = "more-to-come"
	client.EXPECT().ListPods(gomock.Any(), "flightctl", gomock.Any()).Return(pods, nil)

	source, err := NewKubernetesSource(client, []string{"flightctl"})
	require.NoError(t, err)

	_, err = source.Members(context.Background())
	require.ErrorIs(t, err, ErrInventoryUnavailable)
	require.Contains(t, err.Error(), "truncated")
}

func TestKubernetesSourceDeduplicatesNamespaces(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := k8sclient.NewMockK8SClient(ctrl)
	// One call only: a repeated namespace must not be listed twice, or the
	// same pod would appear as two members.
	client.EXPECT().ListPods(gomock.Any(), "flightctl", gomock.Any()).
		Return(&corev1.PodList{Items: []corev1.Pod{
			rendererPod("flightctl-api-1", RoleAPI, corev1.PodRunning),
		}}, nil).Times(1)

	source, err := NewKubernetesSource(client, []string{"flightctl", " flightctl ", ""})
	require.NoError(t, err)

	members, err := source.Members(context.Background())
	require.NoError(t, err)
	require.Len(t, members, 1)
}

// TestKubernetesInstanceIsNamespaceQualified keeps a pod in one namespace
// from answering for a same-named pod in another.
func TestKubernetesInstanceIsNamespaceQualified(t *testing.T) {
	require.NotEqual(t,
		KubernetesInstance("release", "flightctl-worker-abc"),
		KubernetesInstance("internal", "flightctl-worker-abc"))
}
