package registry_config_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/opencontainers/go-digest"
	"sigs.k8s.io/yaml"
)

const (
	nestedSSHHost = "127.0.0.1"
	nestedSSHPort = "2222"
)

var _ = Describe("Registry configuration for VM and Quadlet applications", Label(registryLabel, "agent"), func() {
	var deviceID, scope string

	BeforeEach(func(ctx SpecContext) {
		var err error
		deviceID, scope, err = enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
	})

	It("pulls the private launcher selected by the worker and boots the VM", Label("vm"), Serial, func(ctx SpecContext) {
		_, err := harness.VM.RunSSH([]string{"sudo", "test", "-c", "/dev/kvm"}, nil)
		Expect(err).NotTo(HaveOccurred(), "the prepared guest needs nested KVM to start the VM application")

		By("Publishing a private launcher with a spec-specific layer")
		launcher, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/launcher", config.DefaultVirtLauncherImage, scope)
		Expect(err).NotTo(HaveOccurred())
		endpoint := registry.Authenticated
		Expect(checkPodmanImageOnVM(harness, rootUser, launcher.reference(), false)).To(Succeed())
		Expect(launcher.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		Expect(createRegistryRepository(harness, "launcher-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())

		By("Selecting the private launcher in the worker configuration")
		Expect(configureVMLauncher(launcher.reference())).To(Succeed())

		By("Deploying a VM with a separate Fedora guest disk")
		const name = "private-launcher-vm"
		guestDisk := os.Getenv("FLIGHTCTL_E2E_VM_IMAGE")
		if guestDisk == "" {
			guestDisk = "quay.io/containerdisks/fedora:40"
		}
		app, err := e2e.NewVmApplicationSpec(name, guestDisk)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())

		By("Confirming the launcher download and the nested VM's SSH response")
		Expect(launcher.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.LONG_TIMEOUT, util.POLLING)).To(Succeed())
		Expect(harness.WaitForApplicationSummary(deviceID, util.LONG_TIMEOUT, util.POLLING, v1beta1.ApplicationsSummaryStatusHealthy)).To(Succeed())
		Expect(checkPodmanContainersRunning(harness, rootUser, launcher.reference(), true)).To(Succeed(), "the guest must be running the selected launcher digest")
		Eventually(ctx, scanNestedSSHHostKey).WithArguments(harness).
			WithTimeout(util.LONG_TIMEOUT).WithPolling(util.POLLING).
			Should(ContainSubstring("[" + nestedSSHHost + "]:" + nestedSSHPort + " ssh-ed25519 "))

		By("Removing the VM workload before restoring the worker configuration")
		Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{})).To(Succeed())
	})

	It("pulls a private Quadlet package and mounts a separate private volume artifact", func(ctx SpecContext) {
		By("Publishing a private Quadlet package and a separate private named volume artifact")
		const (
			name       = "private-quadlet"
			volumeName = "private-data"
		)
		workload := registry.URL + "/" + workloadBase
		dir := GinkgoT().TempDir()
		unit := fmt.Sprintf(`[Unit]
Description=Private registry fixture %s
[Container]
Image=%s
Volume=%s:%s:ro
Exec=sleep infinity
[Install]
WantedBy=default.target
`, scope, workload, volumeName, mountPath)
		Expect(os.WriteFile(filepath.Join(dir, "worker.container"), []byte(unit), 0600)).To(Succeed())
		packageRepository := scope + "/package"
		Expect(auxiliary.PublishQuadletApp(ctx, registry.URL+"/"+packageRepository+":"+fixtureTag, dir)).To(Succeed())
		pkg, err := trackRegistryFixture(ctx, registry, packageRepository)
		Expect(err).NotTo(HaveOccurred())

		volumeDir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(volumeDir, markerName), []byte(scope), 0600)).To(Succeed())
		volumeRepository := scope + "/artifact-volume"
		Expect(auxiliary.PublishQuadletVolume(ctx, registry.URL+"/"+volumeRepository+":"+fixtureTag, volumeDir)).To(Succeed())
		volume, err := trackRegistryFixture(ctx, registry, volumeRepository)
		Expect(err).NotTo(HaveOccurred())
		endpoint := registry.Authenticated
		fixtures := []registryImage{pkg, volume}
		for _, fixture := range fixtures {
			Expect(fixture.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		}
		Expect(createRegistryRepository(harness, "quadlet-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		mounted, err := e2e.NewImageVolume(volumeName, volume.reference())
		Expect(err).NotTo(HaveOccurred())
		app, err := e2e.NewQuadletApplicationSpec(name, pkg.reference(), "", nil, mounted)
		Expect(err).NotTo(HaveOccurred())

		By("Rendering with the device agent stopped to separate service lookups from guest pulls")
		nextVersion, err := harness.PrepareNextDeviceVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.StopFlightCtlAgent()).To(Succeed())
		renderStart := time.Now()
		Expect(harness.UpdateDevice(deviceID, setRegistryApps(app))).To(Succeed())
		Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "Quadlet application rendered with the agent stopped", registryRenderAtLeast(nextVersion))).To(Succeed())
		for _, fixture := range fixtures {
			requests, err := endpoint.Requests(ctx, fixture.repository, renderStart)
			Expect(err).NotTo(HaveOccurred())
			Expect(requests).NotTo(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Method": Equal(http.MethodGet), "Path": Equal(fixture.layerPath()), "Status": Equal(http.StatusOK),
			})), "the fixture layer must remain unfetched until the agent starts: %s", fixture.reference())
		}
		artifactIDs, err := localArtifactIDs(harness)
		Expect(err).NotTo(HaveOccurred())
		for _, fixture := range fixtures {
			Expect(artifactIDs).NotTo(ContainElement(digest.Digest(fixture.manifest).Encoded()))
		}

		By("Starting the guest agent and correlating fresh manifest and blob GETs with local artifacts and mounted data")
		since := time.Now()
		Expect(harness.StartAgentWithRetry()).To(Succeed())
		Expect(harness.WaitForDeviceNewRenderedVersion(deviceID, nextVersion)).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		artifactIDs, err = localArtifactIDs(harness)
		Expect(err).NotTo(HaveOccurred())
		for _, fixture := range fixtures {
			Expect(artifactIDs).To(ContainElement(digest.Digest(fixture.manifest).Encoded()))
			Expect(fixture.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
		}
		marker, err := runningVolumeMarker(harness, workload)
		Expect(err).NotTo(HaveOccurred())
		Expect(marker).To(Equal(scope))
	})
})

// scanNestedSSHHostKey reads the host key offered on the nested guest's forwarded SSH port.
func scanNestedSSHHostKey(ctx context.Context, harness *e2e.Harness) (string, error) {
	out, err := harness.VM.RunSSHContext(ctx, []string{"ssh-keyscan", "-t", "ed25519", "-p", nestedSSHPort, nestedSSHHost}, nil)
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

// registryRenderAtLeast checks that the desired spec rendered successfully at or beyond the requested version.
func registryRenderAtLeast(nextVersion int) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		desired, err := strconv.Atoi(device.Version())
		if err != nil {
			return fmt.Errorf("parse desired version: %w", err)
		}
		if desired < nextVersion {
			return fmt.Errorf("desired version %d, want at least %d", desired, nextVersion)
		}
		if !e2e.ConditionStatusExists(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid, v1beta1.ConditionStatusTrue) {
			return fmt.Errorf("desired version %d has not rendered successfully", desired)
		}
		return nil
	}
}

// configureVMLauncher overrides launcher selection for the active renderers and restores it after the spec.
func configureVMLauncher(ref string) error {
	providers := setup.GetDefaultProviders()
	services := []infra.ServiceName{infra.ServiceWorker}
	deltaRunning, err := providers.Lifecycle.IsRunning(infra.ServiceDeltaWorker)
	if err != nil {
		return err
	}
	if deltaRunning {
		services = append(services, infra.ServiceDeltaWorker)
	}
	originals := make(map[infra.ServiceName]string, len(services))
	for _, service := range services {
		original, err := providers.Infra.GetServiceConfig(service)
		if err != nil {
			return err
		}
		originals[service] = original
	}
	restart := func(service infra.ServiceName) error {
		if err := providers.Lifecycle.Restart(service); err != nil {
			return err
		}
		return providers.Lifecycle.WaitForReady(service, util.DURATION_TIMEOUT)
	}
	DeferCleanup(func() error {
		var restoreErr error
		for _, service := range services {
			restoreErr = errors.Join(restoreErr, providers.Infra.SetServiceConfig(service, "config.yaml", originals[service]))
		}
		for _, service := range services {
			restoreErr = errors.Join(restoreErr, restart(service))
		}
		return restoreErr
	})
	for _, service := range services {
		var cfg map[string]any
		if err := yaml.Unmarshal([]byte(originals[service]), &cfg); err != nil {
			return fmt.Errorf("decode %s config: %w", service, err)
		}
		worker, ok := cfg["worker"].(map[string]any)
		if !ok {
			return fmt.Errorf("%s must have a worker configuration section", service)
		}
		vmRender, _ := worker["vmRender"].(map[string]any)
		if vmRender == nil {
			vmRender = make(map[string]any)
			worker["vmRender"] = vmRender
		}
		vmRender["launcherImage"] = ref
		// Use the fixture for every OS on this dedicated deployment during the spec.
		delete(vmRender, "launcherImages")
		updated, err := yaml.Marshal(cfg)
		if err != nil {
			return err
		}
		if err := providers.Infra.SetServiceConfig(service, "config.yaml", string(updated)); err != nil {
			return err
		}
	}
	for _, service := range services {
		if err := restart(service); err != nil {
			return err
		}
	}
	return nil
}

// localArtifactIDs returns the full manifest digests stored by Podman.
func localArtifactIDs(harness *e2e.Harness) ([]string, error) {
	out, err := harness.VM.RunSSH([]string{"sudo", "podman", "artifact", "ls", "--no-trunc", "--format", "'{{.Digest}}'"}, nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out.String()), nil
}
