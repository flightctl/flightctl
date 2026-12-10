package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/flightctl/flightctl/test/e2e/infra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const updaterCatalogKey = "updaters.yaml"
const updaterCatalogRolloutTimeout = 5 * time.Minute

var updaterCatalogServices = []infra.ServiceName{infra.ServiceAPI, infra.ServiceWorker, infra.ServicePeriodic}

type updaterCatalogActivator struct {
	infra     *InfraProvider
	lifecycle infra.ServiceLifecycleProvider
}

func NewUpdaterCatalogActivator(provider *InfraProvider, lifecycle infra.ServiceLifecycleProvider) infra.UpdaterCatalogActivator {
	return &updaterCatalogActivator{infra: provider, lifecycle: lifecycle}
}

func (a *updaterCatalogActivator) Activate(ctx context.Context, release, chart string, revision int64, catalog []byte) error {
	if release == "" || !filepath.IsAbs(chart) || revision <= 0 || len(catalog) == 0 {
		return fmt.Errorf("updater catalog activation requires a Helm release, absolute chart path, positive revision, and complete catalog")
	}
	namespace := a.infra.GetExternalNamespace()
	namespaces := make(map[string]struct{})
	for _, service := range updaterCatalogServices {
		name, _, ns, err := a.infra.GetServiceNamespaceAndMetadata(service)
		if err != nil {
			return err
		}
		deployment, err := a.infra.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("inspect catalog runtime %s/%s: %w", ns, name, err)
		}
		if deployment.Annotations["meta.helm.sh/release-name"] != release ||
			deployment.Annotations["meta.helm.sh/release-namespace"] != namespace {
			return fmt.Errorf("catalog runtime %s/%s does not belong to Helm release %s/%s", ns, name, namespace, release)
		}
		namespaces[ns] = struct{}{}
	}

	digest := sha256.Sum256(catalog)
	configMapName := fmt.Sprintf("firmware-updaters-r%d-%x", revision, digest[:8])
	for ns := range namespaces {
		if err := a.ensureConfigMap(ctx, ns, configMapName, string(catalog)); err != nil {
			return fmt.Errorf("prepare updater catalog ConfigMap %s/%s: %w", ns, configMapName, err)
		}
	}

	args := []string{
		"upgrade", release, chart, "--namespace", namespace,
		"--reuse-values", "--wait", "--timeout", updaterCatalogRolloutTimeout.String(),
		"--set-string", "global.firmwareUpdaterCatalog.configMapName=" + configMapName,
		"--set-string", "global.firmwareUpdaterCatalog.key=" + updaterCatalogKey,
		"--kubeconfig", a.infra.kubeConfig, "--kube-context", a.infra.kubeContext,
	}
	rolloutCtx, cancel := context.WithTimeout(ctx, updaterCatalogRolloutTimeout+time.Minute)
	defer cancel()
	if err := exec.CommandContext(rolloutCtx, "helm", args...).Run(); err != nil { //nolint:gosec // arguments come from the opted-in e2e deployment
		return fmt.Errorf("roll out updater catalog revision %d on Helm release %s/%s (inspect release status and pod events in the dedicated context): %w",
			revision, namespace, release, err)
	}
	for _, service := range updaterCatalogServices {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.lifecycle.WaitForReady(service, updaterCatalogRolloutTimeout); err != nil {
			return fmt.Errorf("wait for %s after updater catalog rollout: %w", service, err)
		}
	}
	return nil
}

func (a *updaterCatalogActivator) ensureConfigMap(ctx context.Context, namespace, name, catalog string) error {
	configMaps := a.infra.client.CoreV1().ConfigMaps(namespace)
	immutable := true
	_, err := configMaps.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Immutable:  &immutable,
		Data:       map[string]string{updaterCatalogKey: catalog},
	}, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	existing, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if existing.Immutable == nil || !*existing.Immutable || existing.Data[updaterCatalogKey] != catalog {
		return fmt.Errorf("existing ConfigMap differs from the immutable catalog")
	}
	return nil
}
