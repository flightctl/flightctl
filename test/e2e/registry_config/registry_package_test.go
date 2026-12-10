package registry_config_test

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/opencontainers/go-digest"
	"sigs.k8s.io/yaml"
)

func testPrivateVMLauncher(ctx SpecContext, harness *e2e.Harness, deviceID, scope string) {
	_, err := harness.VM.RunSSH([]string{"sudo", "test", "-c", "/dev/kvm"}, nil)
	Expect(err).NotTo(HaveOccurred(), "the prepared guest needs nested KVM to start the VM application")

	By("Publishing a private launcher with a spec-specific layer")
	launcher, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/launcher", config.DefaultVirtLauncherImage, scope)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(launcher.remove, registry.URL)
	endpoint := registry.Authenticated
	Expect(launcher.checkAbsent(harness)).To(Succeed())
	Expect(launcher.checkFixtureCredentials(harness, endpoint)).To(Succeed())
	Expect(createRegistryRepository(harness, "launcher-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())

	By("Selecting the private launcher in the worker configuration")
	configureVMLauncher(launcher.reference())

	By("Deploying a VM with a separate Fedora guest disk")
	const name = "private-launcher-vm"
	guestDisk := os.Getenv("FLIGHTCTL_E2E_VM_IMAGE")
	if guestDisk == "" {
		guestDisk = "quay.io/containerdisks/fedora:40"
	}
	app, err := e2e.NewVmApplicationSpec(name, guestDisk)
	Expect(err).NotTo(HaveOccurred())
	since := time.Now()
	Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(app))).To(Succeed())

	By("Confirming the launcher download and the nested VM's SSH response")
	Expect(launcher.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
	Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.LONG_TIMEOUT, util.POLLING)).To(Succeed())
	Expect(harness.WaitForApplicationSummary(deviceID, util.LONG_TIMEOUT, util.POLLING, v1beta1.ApplicationsSummaryStatusHealthy)).To(Succeed())
	containers, err := harness.VM.RunSSH([]string{"sudo", "podman", "ps", "--filter", "ancestor=" + launcher.reference(), "--quiet"}, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.Fields(containers.String())).NotTo(BeEmpty(), "the guest must be running the selected launcher digest")
	// The forwarded port returns a host key once the nested guest's sshd is ready.
	Eventually(ctx, func(g Gomega) {
		out, err := harness.VM.RunSSH([]string{"ssh-keyscan", "-t", "ed25519", "-p", "2222", "127.0.0.1"}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out.String()).To(ContainSubstring("[127.0.0.1]:2222 ssh-ed25519 "))
	}, util.LONG_TIMEOUT, util.POLLING).Should(Succeed())

	By("Removing the VM workload before restoring the worker configuration")
	Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps())).To(Succeed())
}

func configureVMLauncher(ref string) {
	GinkgoHelper()
	providers := setup.GetDefaultProviders()
	services := []infra.ServiceName{infra.ServiceWorker}
	deltaRunning, err := providers.Lifecycle.IsRunning(infra.ServiceDeltaWorker)
	Expect(err).NotTo(HaveOccurred())
	if deltaRunning {
		services = append(services, infra.ServiceDeltaWorker)
	}
	originals := make(map[infra.ServiceName]string, len(services))
	for _, service := range services {
		original, err := providers.Infra.GetServiceConfig(service)
		Expect(err).NotTo(HaveOccurred())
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
		Expect(yaml.Unmarshal([]byte(originals[service]), &cfg)).To(Succeed())
		worker, ok := cfg["worker"].(map[string]any)
		Expect(ok).To(BeTrue(), "%s must have a worker configuration section", service)
		vmRender, _ := worker["vmRender"].(map[string]any)
		if vmRender == nil {
			vmRender = make(map[string]any)
			worker["vmRender"] = vmRender
		}
		vmRender["launcherImage"] = ref
		// Use the fixture for every OS on this dedicated deployment during the spec.
		delete(vmRender, "launcherImages")
		updated, err := yaml.Marshal(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(providers.Infra.SetServiceConfig(service, "config.yaml", string(updated))).To(Succeed())
	}
	for _, service := range services {
		Expect(restart(service)).To(Succeed())
	}
}

func testPrivateQuadletArtifacts(ctx SpecContext, harness *e2e.Harness, deviceID, scope string) {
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
	bundle := filepath.Join(dir, "quadlet.tar.gz")
	_, err := registryFixtureCommand(ctx, "tar", "-czf", bundle, "-C", dir, "worker.container")
	Expect(err).NotTo(HaveOccurred())
	pkg, err := publishRegistryArtifact(ctx, registry, scope+"/package", bundle)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(pkg.remove, registry.URL)
	markerFile := filepath.Join(dir, markerName)
	Expect(os.WriteFile(markerFile, []byte(scope), 0600)).To(Succeed())
	volume, err := publishRegistryArtifact(ctx, registry, scope+"/artifact-volume", markerFile)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(volume.remove, registry.URL)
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
	harness.WaitForDeviceContents(deviceID, "Quadlet application rendered with the agent stopped", func(device *v1beta1.Device) bool {
		if device == nil || device.Status == nil {
			return false
		}
		desired, err := strconv.Atoi(device.Version())
		valid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		return err == nil && desired >= nextVersion && valid != nil && valid.Status == v1beta1.ConditionStatusTrue
	}, e2e.TIMEOUT)
	for _, fixture := range fixtures {
		requests, err := endpoint.Requests(ctx, fixture.repository, renderStart)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("Registry requests for %s before guest start: %d\n", fixture.repository, len(requests))
	}
	artifactIDs, err := localArtifactIDs(harness)
	Expect(err).NotTo(HaveOccurred())
	for _, fixture := range fixtures {
		Expect(artifactIDs).NotTo(ContainElement(digest.Digest(fixture.manifest).Encoded()))
	}

	By("Starting the guest agent and correlating fresh manifest and blob GETs with local artifacts and mounted data")
	since := time.Now()
	Expect(harness.StartFlightCtlAgent()).To(Succeed())
	Expect(harness.WaitForDeviceNewRenderedVersion(deviceID, nextVersion)).To(Succeed())
	Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
	artifactIDs, err = localArtifactIDs(harness)
	Expect(err).NotTo(HaveOccurred())
	for _, fixture := range fixtures {
		Expect(artifactIDs).To(ContainElement(digest.Digest(fixture.manifest).Encoded()))
		Expect(fixture.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
	}
	marker, err := runningVolumeMarker(harness, workload)
	Expect(err).NotTo(HaveOccurred())
	Expect(marker).To(Equal(scope))
}

func publishRegistryArtifact(ctx context.Context, registry *auxiliary.Registry, repository, file string) (registryImage, error) {
	tag := registry.URL + "/" + repository + ":" + fixtureTag
	if _, err := registryFixtureCommand(ctx, "podman", "artifact", "add", tag, file); err != nil {
		return registryImage{}, err
	}
	defer func() { _, _ = registryFixtureCommand(ctx, "podman", "artifact", "rm", tag) }()
	if _, err := registryFixtureCommand(ctx, "podman", "artifact", "push", "--tls-verify=false", tag); err != nil {
		return registryImage{}, err
	}
	return readRegistryFixture(ctx, registry, repository)
}

func localArtifactIDs(harness *e2e.Harness) ([]string, error) {
	out, err := harness.VM.RunSSH([]string{"sudo", "podman", "artifact", "ls", "--no-trunc", "--format", "'{{.Digest}}'"}, nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out.String()), nil
}
