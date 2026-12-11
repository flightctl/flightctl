package registry_config_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

const helmRegistryRelease = "private-chart"

type registryChart struct {
	registryImage
	name, version, marker string
}

// reference addresses the chart at the spec-owned registry listener.
func (c registryChart) reference() string {
	return c.endpoint + "/" + c.repository + ":" + c.version
}

// tagPath identifies a manifest request by Helm chart version.
func (c registryChart) tagPath() string {
	return "/v2/" + c.repository + "/manifests/" + c.version
}

// prepareHelmRegistryDevice migrates the enrolled guest to the MicroShift fixture.
func prepareHelmRegistryDevice(ctx SpecContext, h *e2e.Harness) (deviceID, scope string, err error) {
	deviceID, scope, err = enrollRegistryDevice(ctx, h)
	if err != nil {
		return "", "", err
	}
	if _, err := h.ResolveImage(registry.URL, util.DeviceImageRegistryPath, util.DeviceTags.V12); err != nil {
		return "", "", fmt.Errorf("resolve the MicroShift image before migration: %w", err)
	}
	image := h.GetDeviceImageRefForFleet(registry.Host, registry.Port, util.DeviceTags.V12)
	if err := h.UpdateDeviceAndWaitForVersion(deviceID, func(device *v1beta1.Device) {
		device.Spec.Os = &v1beta1.DeviceOsSpec{Image: image}
	}); err != nil {
		return "", "", err
	}
	if err := h.EnsureMicroshiftConfigs(); err != nil {
		return "", "", err
	}
	if err := h.WaitForMicroshiftReady(e2e.MicroshiftKubeconfigPath); err != nil {
		return "", "", err
	}
	if err := waitForRegistryConfig(ctx, h, deviceID); err != nil {
		return "", "", err
	}
	return deviceID, scope, h.PathDoesNotExistOnDevice(consts.HelmRegistryConfigPath)
}

// publishRegistryCharts publishes the dependency separately so its installed
// marker requires a registry download.
func publishRegistryCharts(ctx SpecContext, h *e2e.Harness, endpoint auxiliary.RegistryEndpoint, scope, version string, withDependency bool) ([]registryChart, error) {
	dir := GinkgoT().TempDir()
	ca, err := infra.DeltaWorkerRegistryCACert()
	if err != nil {
		return nil, err
	}
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca, 0600); err != nil {
		return nil, err
	}
	parent := registryChart{
		registryImage: registryImage{endpoint: endpoint.HostPort, repository: scope + "/parent"},
		name:          "parent", version: version, marker: "parent-" + version,
	}
	charts := []registryChart{parent}
	var dependency string
	if withDependency {
		child := registryChart{
			registryImage: registryImage{endpoint: endpoint.HostPort, repository: scope + "/dependencies/child"},
			name:          "child", version: version, marker: "child-" + version,
		}
		if err := child.publish(ctx, h, dir, caPath, ""); err != nil {
			return nil, err
		}
		charts = append(charts, child)
		dependency = fmt.Sprintf("dependencies:\n- name: child\n  version: %s\n  repository: oci://%s/%s/dependencies\n", version, endpoint.HostPort, scope)
	}
	if err := charts[0].publish(ctx, h, dir, caPath, dependency); err != nil {
		return nil, err
	}
	return charts, nil
}

// packageChart bundles a marker template and declares any remote dependency.
func (c registryChart) packageChart(ctx context.Context, dir, dependency string) (string, error) {
	chartDir := filepath.Join(dir, c.name)
	if err := os.MkdirAll(filepath.Join(chartDir, "templates"), 0700); err != nil {
		return "", err
	}
	metadata := fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n%s", c.name, c.version, dependency)
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(metadata), 0600); err != nil {
		return "", err
	}
	marker := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: registry-%s\ndata:\n  marker: %q\n", c.name, c.marker)
	if err := os.WriteFile(filepath.Join(chartDir, "templates", "marker.yaml"), []byte(marker), 0600); err != nil {
		return "", err
	}
	pkg := filepath.Join(dir, c.name+"-"+c.version+".tgz")
	if dependency == "" {
		_, err := registryFixtureCommand(ctx, "helm", "package", chartDir, "--destination", dir)
		return pkg, err
	}
	// Helm package requires vendoring; a plain archive leaves the device to fetch the subchart.
	_, err := registryFixtureCommand(ctx, "tar", "-czf", pkg, "-C", dir, c.name)
	return pkg, err
}

// publish uploads the package and records the manifest and layer for request assertions.
func (c *registryChart) publish(ctx SpecContext, h *e2e.Harness, dir, caPath, dependency string) error {
	pkg, err := c.packageChart(ctx, dir, dependency)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(pkg)
	if err != nil {
		return err
	}
	c.layer = digest.FromBytes(data).String()
	prefix := strings.TrimSuffix(c.repository, "/"+c.name)
	if _, err := registryFixtureCommand(ctx, "helm", "push", pkg, "oci://"+registry.URL+"/"+prefix,
		"--ca-file", caPath, "--registry-config", filepath.Join(dir, "registry.json")); err != nil {
		return err
	}
	DeferCleanup(c.removeChart, registry.URL, NodeTimeout(util.TIMEOUT))
	manifest, err := h.ResolveImage(registry.URL, c.repository, c.version)
	if err != nil {
		return err
	}
	c.manifest = manifest.Digest.String()
	return nil
}

// removeChart deletes the version published to the shared backing registry.
func (c registryChart) removeChart(ctx SpecContext, backend string) error {
	_, err := registryFixtureCommand(ctx, "skopeo", "delete", "--tls-verify=false", "docker://"+backend+"/"+c.repository+":"+c.version)
	return err
}

// checkPrincipal confirms the fixture accepts the principal for the expected manifest.
func (c registryChart) checkPrincipal(h *e2e.Harness, principal auxiliary.RegistryCredential) error {
	manifest, err := h.ResolveImageWithCredentials(c.endpoint, c.repository, c.version, principal.Username, principal.Password)
	if err != nil || manifest.Digest.String() != c.manifest {
		return fmt.Errorf("could not verify fixture principal %s for %s", principal.Username, c.reference())
	}
	return nil
}

// startHelmRegistryUpdate waits for the exact chart to render before opening the guest request window.
func startHelmRegistryUpdate(ctx SpecContext, h *e2e.Harness, deviceID, namespace string, baseline int, endpoint auxiliary.RegistryEndpoint, charts []registryChart, config *v1beta1.ConfigProviderSpec) (version int, since time.Time, err error) {
	chart := charts[0]
	app, err := e2e.NewHelmApplicationSpec(helmRegistryRelease, chart.reference(), namespace, nil)
	if err != nil {
		return 0, time.Time{}, err
	}
	if err := h.StopFlightCtlAgent(); err != nil {
		return 0, time.Time{}, err
	}
	renderStart := time.Now()
	if err := h.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
		setRegistryApps(app)(device)
		if config != nil {
			e2e.SetDeviceConfig(*config)(device)
		}
	}); err != nil {
		return 0, time.Time{}, err
	}
	err = wait.PollUntilContextTimeout(ctx, util.POLLING, util.TIMEOUT, true, func(ctx context.Context) (bool, error) {
		resp, err := h.Client.GetRenderedDeviceWithResponse(ctx, deviceID, nil)
		if err != nil || resp.JSON200 == nil || resp.JSON200.Spec == nil || resp.JSON200.Spec.Applications == nil {
			return false, err
		}
		candidate, err := strconv.Atoi(resp.JSON200.Version())
		if err != nil || candidate <= baseline {
			return false, nil
		}
		for _, app := range *resp.JSON200.Spec.Applications {
			helm, err := app.AsHelmApplication()
			if err != nil || lo.FromPtr(helm.Name) != helmRegistryRelease {
				continue
			}
			image, err := helm.AsImageApplicationProviderSpec()
			if err == nil && image.Image == chart.reference() {
				version = candidate
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("wait for %s to render after version %d: %w", chart.reference(), baseline, err)
	}
	for _, chart := range charts {
		requests, err := endpoint.Requests(ctx, chart.repository, renderStart)
		if err != nil {
			return 0, time.Time{}, err
		}
		GinkgoWriter.Printf("Chart %s requests with the guest agent stopped: %d\n", chart.reference(), len(requests))
	}
	since = time.Now()
	return version, since, h.StartAgentWithRetry()
}

// waitForHelmRegistryUpdate reads only status fields when polling a version that may carry authored auth.
func waitForHelmRegistryUpdate(ctx SpecContext, h *e2e.Harness, deviceID string, version, previous int, failed bool) error {
	desired := strconv.Itoa(version)
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := h.GetDevice(deviceID)
		if err != nil || device.Status == nil || device.Version() != desired {
			return false, err
		}
		valid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		if valid == nil || valid.Status != v1beta1.ConditionStatusTrue {
			return false, nil
		}
		applied, err := e2e.GetRenderedVersion(device)
		if err != nil {
			return false, nil
		}
		if !failed {
			return applied == version && device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate, nil
		}
		if applied != previous {
			return false, fmt.Errorf("expected previous applied version %d, got %d", previous, applied)
		}
		updating := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		return updating != nil && updating.Status == v1beta1.ConditionStatusFalse && updating.Reason == string(v1beta1.UpdateStateError) &&
			strings.Contains(updating.Message, "prefetch failed"), nil
	})
	if err != nil {
		return fmt.Errorf("wait for Helm update %d (expect prefetch failure: %t): %w", version, failed, err)
	}
	return nil
}

// checkMarker reads the chart's ConfigMap from the guest's MicroShift cluster.
func (c registryChart) checkMarker(ctx SpecContext, h *e2e.Harness, namespace string) error {
	out, err := h.VM.RunSSHContext(ctx, []string{"sudo", "oc", "--kubeconfig=" + e2e.MicroshiftKubeconfigPath,
		"-n", namespace, "get", "configmap", "registry-" + c.name, "-o", "jsonpath='{.data.marker}'"}, nil)
	if err != nil {
		return err
	}
	if out.String() != c.marker {
		return fmt.Errorf("chart %s marker: got %q, want %q", c.name, out.String(), c.marker)
	}
	return nil
}

// checkChartRequests accepts anonymous challenges, but rejects any other principal and requires
// the exact unique chart layer on success. Status and markers tie the window to the guest update.
func (c registryChart) checkChartRequests(ctx SpecContext, endpoint auxiliary.RegistryEndpoint, since time.Time, username string, failed bool) error {
	requests, err := endpoint.Requests(ctx, c.repository, since)
	if err != nil {
		return err
	}
	var manifest, layer, rejected bool
	for _, r := range requests {
		if r.Scheme != "https" || (r.Username != username && !(r.Username == "" && r.Status == http.StatusUnauthorized)) {
			return fmt.Errorf("unexpected scheme or principal for %s: %+v", c.reference(), r)
		}
		isManifest := r.Path == c.tagPath() || r.Path == c.manifestPath()
		if failed {
			if r.Status != http.StatusUnauthorized {
				return fmt.Errorf("expected HTTP 401 for %s: %+v", c.reference(), r)
			}
			rejected = rejected || (r.Username == username && isManifest)
			continue
		}
		if r.Method == http.MethodGet && successfulRegistryRequest(r) {
			manifest = manifest || isManifest
			layer = layer || r.Path == c.layerPath()
		}
	}
	if (failed && !rejected) || (!failed && !(manifest && layer)) {
		return fmt.Errorf("missing chart requests for %s as %q (expect failure: %t): %+v", c.reference(), username, failed, requests)
	}
	return nil
}
