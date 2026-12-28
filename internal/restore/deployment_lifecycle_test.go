package restore

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	lifecycleExternalNamespace = "flightctl-external"
	lifecycleInternalNamespace = "flightctl-internal"
)

var lifecycleOptionalDeployments = []string{
	"flightctl-imagebuilder-api",
	"flightctl-imagebuilder-worker",
	"flightctl-alert-exporter",
	"flightctl-alertmanager-proxy",
}

var lifecycleRequiredDeployments = []string{
	"flightctl-api",
	"flightctl-worker",
	"flightctl-delta-worker",
	"flightctl-periodic",
}

type lifecycleDeployment struct {
	name            string
	namespace       string
	replicas        int32
	defaultReplicas bool
}

type lifecycleFailure struct {
	name string
	err  error
}

// newLifecycleClient uses distinct namespaces and replica counts, including zero
// and an omitted replica count, to exercise restoration of the original state.
func newLifecycleClient() (*fake.Clientset, []lifecycleDeployment) {
	deployments := []lifecycleDeployment{
		{name: "flightctl-api", namespace: lifecycleExternalNamespace, replicas: 3},
		{name: "flightctl-worker", namespace: lifecycleInternalNamespace, replicas: 2},
		{name: "flightctl-delta-worker", namespace: lifecycleInternalNamespace, replicas: 0},
		{name: "flightctl-periodic", namespace: lifecycleInternalNamespace, replicas: 1, defaultReplicas: true},
		{name: "flightctl-imagebuilder-api", namespace: lifecycleExternalNamespace, replicas: 2},
		{name: "flightctl-imagebuilder-worker", namespace: lifecycleInternalNamespace, replicas: 0},
		{name: "flightctl-alert-exporter", namespace: lifecycleInternalNamespace, replicas: 1, defaultReplicas: true},
		{name: "flightctl-alertmanager-proxy", namespace: lifecycleExternalNamespace, replicas: 3},
	}
	objects := make([]runtime.Object, 0, len(deployments))
	for _, dep := range deployments {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: dep.name, Namespace: dep.namespace},
		}
		if !dep.defaultReplicas {
			replicas := dep.replicas
			deployment.Spec.Replicas = &replicas
		}
		objects = append(objects, deployment)
	}
	return fake.NewSimpleClientset(objects...), deployments
}

// removeLifecycleDeployments simulates components absent from the chart.
func removeLifecycleDeployments(ctx context.Context, client *fake.Clientset, deployments []lifecycleDeployment, names []string) error {
	for _, name := range names {
		for _, dep := range deployments {
			if dep.name == name {
				if err := client.AppsV1().Deployments(dep.namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (f lifecycleFailure) react(action k8stesting.Action) (bool, runtime.Object, error) {
	var name string
	switch action := action.(type) {
	case k8stesting.GetAction:
		name = action.GetName()
	case k8stesting.UpdateAction:
		deployment, ok := action.GetObject().(*appsv1.Deployment)
		if !ok || deployment == nil {
			return false, nil, nil
		}
		name = deployment.Name
	}
	if name != f.name {
		return false, nil, nil
	}
	return true, nil, f.err
}
