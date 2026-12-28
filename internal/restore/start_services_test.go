package restore

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

type startServicesCase struct {
	name      string
	missing   []string
	verb      string
	failure   lifecycleFailure
	wantError bool
}

func TestKubernetesRestoreDeployer_StartServicesOptionalDeployments(t *testing.T) {
	cases := []startServicesCase{
		{name: "When all deployments exist it should restore their original replica counts"},
		{name: "When all optional deployments are absent it should restore the remaining deployments", missing: lifecycleOptionalDeployments},
	}
	for _, name := range lifecycleOptionalDeployments {
		cases = append(cases, startServicesCase{
			name:    fmt.Sprintf("When %s is absent it should restore the remaining deployments", name),
			missing: []string{name},
		})
		for _, verb := range []string{"get", "update"} {
			cases = append(cases, startServicesCase{
				name:      fmt.Sprintf("When %s for %s is forbidden it should report the error", verb, name),
				verb:      verb,
				failure:   lifecycleFailure{name: name, err: apierrors.NewForbidden(appsv1.Resource("deployments"), name, nil)},
				wantError: true,
			})
		}
		cases = append(cases, startServicesCase{
			name:      fmt.Sprintf("When updating %s returns not found it should report the error", name),
			verb:      "update",
			failure:   lifecycleFailure{name: name, err: apierrors.NewNotFound(appsv1.Resource("deployments"), name)},
			wantError: true,
		})
	}
	for _, name := range lifecycleRequiredDeployments {
		cases = append(cases, startServicesCase{
			name:      fmt.Sprintf("When required %s is absent it should report the error", name),
			missing:   []string{name},
			wantError: true,
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func (tc startServicesCase) run(t *testing.T) {
	ctx := context.Background()
	log, _ := test.NewNullLogger()
	client, deployments := newLifecycleClient()
	d := NewKubernetesRestoreDeployer(log,
		WithRestoreNamespace(lifecycleExternalNamespace),
		WithRestoreInternalNamespace(lifecycleInternalNamespace),
		WithRestoreClientset(client),
		WithRestoreRestConfig(&rest.Config{}),
	)
	t.Logf("absent deployments=%v; injected %s error for %s: %v", tc.missing, tc.verb, tc.failure.name, tc.failure.err)
	require.NoError(t, d.StopServices(ctx))
	require.NoError(t, removeLifecycleDeployments(ctx, client, deployments, tc.missing))
	originalReactors := client.ReactionChain
	if tc.failure.err != nil {
		client.PrependReactor(tc.verb, "deployments", tc.failure.react)
	}
	err := d.StartServices(ctx)
	// Remove failure injection before inspecting the resulting deployment state.
	client.ReactionChain = originalReactors
	if tc.wantError {
		require.Error(t, err)
		if tc.failure.err != nil {
			require.ErrorIs(t, err, tc.failure.err)
		} else {
			require.True(t, apierrors.IsNotFound(err), "%v", err)
			require.ErrorContains(t, err, tc.missing[0])
		}
		// A restart error must not prevent the other stopped services recovering.
		for _, dep := range deployments {
			if slices.Contains(tc.missing, dep.name) || dep.name == tc.failure.name {
				continue
			}
			deployment, getErr := client.AppsV1().Deployments(dep.namespace).Get(ctx, dep.name, metav1.GetOptions{})
			require.NoError(t, getErr)
			require.NotNil(t, deployment.Spec.Replicas, dep.name)
			require.Equal(t, dep.replicas, *deployment.Spec.Replicas, dep.name)
		}
		return
	}
	require.NoError(t, err)
	for _, dep := range deployments {
		if slices.Contains(tc.missing, dep.name) {
			_, err := client.AppsV1().Deployments(dep.namespace).Get(ctx, dep.name, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "%s should remain absent: %v", dep.name, err)
			continue
		}
		deployment, err := client.AppsV1().Deployments(dep.namespace).Get(ctx, dep.name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, deployment.Spec.Replicas, dep.name)
		require.Equal(t, dep.replicas, *deployment.Spec.Replicas, dep.name)
	}
}
