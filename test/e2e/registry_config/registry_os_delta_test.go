package registry_config_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/oci"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
)

type osDeltaFixture struct {
	target    registryImage
	delta     registryImage
	endpoint  auxiliary.PrivateTLSListener
	storage   *remote.Repository
	manifest  ocispec.Descriptor
	payload   ocispec.Descriptor
	stagePath string
	render    osRegistryRender
	before    osRegistryState
}

var _ = Describe(osRegistryDescribe+" and hosted deltas", Label(registryLabel, "agent", "os", "vm", "slow", "standalone", "delta"), Serial, func() {
	var harness *e2e.Harness
	var deviceID string
	var before osRegistryState

	BeforeEach(func(ctx SpecContext) {
		harness = e2e.GetWorkerHarness()
		var err error
		deviceID, _, before, err = enrollOSRegistryDevice(ctx, harness, true)
		Expect(err).NotTo(HaveOccurred())
	})

	It("When an OS delta is hosted separately it should pull and apply it using the delta Repository credential", func(ctx SpecContext) {
		By("Booting a private source and waiting for the control plane to render a separately hosted delta")
		fixture, err := prepareOSDeltaFixture(ctx, harness, deviceID, before, true)
		Expect(err).NotTo(HaveOccurred())

		By("Checking that the guest pulls the delta with the reader credential and boots the target")
		since := time.Now()
		Expect(harness.StartFlightCtlAgent()).To(Succeed())
		after, err := waitForOSRegistryBoot(ctx, harness, deviceID, fixture.target.reference(), fixture.target.manifest, fixture.render.version, fixture.before.bootID)
		Expect(err).NotTo(HaveOccurred())
		Expect(fixture.delta.checkPull(ctx, fixture.endpoint.RegistryEndpoint, since, fixture.endpoint.AlternateUsername, verifiedHTTPS)).To(Succeed())
		harness.WaitForDeviceContents(deviceID, "reported delta was applied to the booted OS target",
			osDeltaOutcomeForTarget(fixture.target.manifest, v1beta1.DeviceDeltaApplyOutcomeApplied), util.TIMEOUT_5M)
		err = checkOSRegistryStage(ctx, harness, fixture.stagePath, fixture.before, after)
		Expect(err).NotTo(HaveOccurred())
	})

	It("When a separately hosted OS delta is unusable it should fall back using the full-image Repository credential", Label("fallback"), func(ctx SpecContext) {
		By("Making only the delta payload unavailable after its hint is rendered")
		fixture, err := prepareOSDeltaFixture(ctx, harness, deviceID, before, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(removeOSDeltaPayload(ctx, fixture)).To(Succeed())
		render, err := waitForOSRegistryRender(ctx, harness, deviceID, fixture.target.reference(), fixture.before.version, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(render.delta).To(Equal(fixture.render.delta))

		By("Observing the authenticated delta failure, the full-image pull, and the target boot")
		since := time.Now()
		Expect(harness.StartFlightCtlAgent()).To(Succeed())
		_, err = waitForOSRegistryBoot(ctx, harness, deviceID, fixture.target.reference(), fixture.target.manifest, render.version, fixture.before.bootID)
		Expect(err).NotTo(HaveOccurred())
		Expect(checkOSDeltaFallback(ctx, fixture, registry.Authenticated, since)).To(Succeed())
		harness.WaitForDeviceContents(deviceID, "reported fallback for the booted OS target",
			osDeltaOutcomeForTarget(fixture.target.manifest, v1beta1.DeviceDeltaApplyOutcomeFallback), util.TIMEOUT_5M)
	})
})

// osDeltaOutcomeForTarget matches a reported delta outcome for the booted target digest.
func osDeltaOutcomeForTarget(targetDigest string, outcome v1beta1.DeviceDeltaApplyOutcomeType) func(*v1beta1.Device) bool {
	return func(device *v1beta1.Device) bool {
		return device.Status != nil && device.Status.Os.ImageDigest == targetDigest && device.Status.Os.LastDelta != nil &&
			device.Status.Os.LastDelta.Outcome == outcome
	}
}

// prepareOSDeltaFixture leaves the agent stopped with a real delta hint ready to consume.
func prepareOSDeltaFixture(ctx SpecContext, harness *e2e.Harness, deviceID string, initial osRegistryState, observeStage bool) (osDeltaFixture, error) {
	var fixture osDeltaFixture
	testID := harness.GetTestIDFromContext()
	repository := infra.OSRegistryDeltaPath + "/" + testID
	full := registry.Authenticated
	if err := createPrivateOSRepository(harness, "os-delta-target", repository, full); err != nil {
		return fixture, err
	}
	source, err := copyOSDeltaSource(ctx, repository)
	if err != nil {
		return fixture, err
	}
	if err := harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{ref: source.reference()}.apply); err != nil {
		return fixture, err
	}
	render, err := waitForOSRegistryRender(ctx, harness, deviceID, source.reference(), initial.version, false)
	if err != nil {
		return fixture, err
	}
	fixture.before, err = waitForOSRegistryBoot(ctx, harness, deviceID, source.reference(), source.manifest, render.version, initial.bootID)
	if err != nil {
		return fixture, err
	}
	fixture.target, err = publishOSRegistryImage(ctx, harness, repository, full.HostPort)
	if err != nil {
		return fixture, err
	}
	fixture.endpoint, err = registry.StartPrivateTLSListener(ctx)
	if err != nil {
		return fixture, err
	}
	DeferCleanup(fixture.endpoint.Terminate)
	if fixture.endpoint.HostPort == full.HostPort {
		return fixture, fmt.Errorf("OS delta requires a different registry authority")
	}
	if err := probeRegistry(ctx, harness, verifiedHTTPS+"://"+fixture.endpoint.HostPort, 0, http.StatusUnauthorized, "--insecure"); err != nil {
		return fixture, err
	}
	artifactPath := repository + "/artifact"
	if err := createOSDeltaRepositories(harness, fixture.endpoint, artifactPath); err != nil {
		return fixture, err
	}
	update := osRegistryUpdate{ref: fixture.target.reference()}
	if observeStage {
		var probe v1beta1.ConfigProviderSpec
		probe, fixture.stagePath, err = osRegistryStageProbe(harness)
		if err != nil {
			return fixture, err
		}
		update.configs = []v1beta1.ConfigProviderSpec{probe}
	}
	if err := harness.StopFlightCtlAgent(); err != nil {
		return fixture, err
	}
	if err := harness.UpdateDeviceWithRetries(deviceID, update.apply); err != nil {
		return fixture, err
	}
	fixture.render, err = waitForOSRegistryRender(ctx, harness, deviceID, fixture.target.reference(), fixture.before.version, true)
	if err != nil {
		return fixture, err
	}
	prefix := fixture.endpoint.HostPort + "/" + artifactPath + "@"
	hintDigest, found := strings.CutPrefix(fixture.render.delta, prefix)
	if !found {
		return fixture, fmt.Errorf("OS delta hint %q does not reference %s", fixture.render.delta, prefix)
	}
	fixture.storage, err = osDeltaBackingRepository(ctx, artifactPath)
	if err != nil {
		return fixture, err
	}
	fixture.manifest, err = fixture.storage.Resolve(ctx, hintDigest)
	if err != nil {
		return fixture, err
	}
	DeferCleanup(fixture.storage.Delete, fixture.manifest, NodeTimeout(util.TIMEOUT))
	fixture.payload, err = findOSDeltaPayload(ctx, fixture)
	if err != nil {
		return fixture, err
	}
	fixture.delta = registryImage{endpoint: fixture.endpoint.HostPort, repository: artifactPath, manifest: hintDigest, layer: fixture.payload.Digest.String()}
	return fixture, nil
}

// copyOSDeltaSource preserves the platform manifest so the booted source digest is available to the worker.
func copyOSDeltaSource(ctx SpecContext, repository string) (registryImage, error) {
	const sourceTag = "source"
	base := registry.URL + "/" + util.DeviceImageRegistryPath + ":" + util.DeviceTags.Base
	name := registry.URL + "/" + repository + ":" + sourceTag
	if _, err := registryFixtureCommand(ctx, "skopeo", "copy", "--preserve-digests", "--src-tls-verify=false", "--dest-tls-verify=false", "docker://"+base, "docker://"+name); err != nil {
		return registryImage{}, err
	}
	return trackTaggedRegistryFixture(ctx, registry, repository, sourceTag)
}

// createOSDeltaRepositories separates the server's writer from the guest's reader.
func createOSDeltaRepositories(harness *e2e.Harness, endpoint auxiliary.PrivateTLSListener, repository string) error {
	ca := base64.StdEncoding.EncodeToString(endpoint.CA)
	writer, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
	if err != nil {
		return err
	}
	reader, err := dockerRegistryAuth(endpoint.AlternateUsername, endpoint.AlternatePassword)
	if err != nil {
		return err
	}
	id := harness.GetTestIDFromContext()
	if err := createOCIRegistryRepository(harness, "os-delta-writer-"+id, v1beta1.OciRepoSpec{
		Registry: endpoint.HostPort, Repository: &repository, OciAuth: writer, CaCrt: &ca,
		AccessMode: lo.ToPtr(v1beta1.ReadWrite), DeltaStorageTarget: lo.ToPtr(true), DevicePullAccess: lo.ToPtr(false),
	}); err != nil {
		return err
	}
	return createOCIRegistryRepository(harness, "os-delta-reader-"+id, v1beta1.OciRepoSpec{
		Registry: endpoint.HostPort, Repository: &repository, OciAuth: reader, CaCrt: &ca,
		AccessMode: lo.ToPtr(v1beta1.Read), DevicePullAccess: lo.ToPtr(true),
	})
}

// osDeltaBackingRepository uses the fixture's anonymous backing view for manifest reads and cleanup.
func osDeltaBackingRepository(ctx context.Context, path string) (*remote.Repository, error) {
	ca, err := infra.DeltaWorkerRegistryCACert()
	if err != nil {
		return nil, err
	}
	return oci.BuildOciRepoRef(ctx, &domain.OciRepoSpec{Registry: registry.URL, CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(ca))}, registry.URL+"/"+path)
}

// findOSDeltaPayload identifies a layer unique to the delta, excluding the embedded target manifest.
func findOSDeltaPayload(ctx context.Context, fixture osDeltaFixture) (ocispec.Descriptor, error) {
	body, err := content.FetchAll(ctx, fixture.storage, fixture.manifest)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return ocispec.Descriptor{}, err
	}
	target, err := osDeltaBackingRepository(ctx, fixture.target.repository)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	for _, layer := range manifest.Layers {
		if layer.Size == 0 || layer.Digest.String() == fixture.target.manifest {
			continue
		}
		present, err := target.Blobs().Exists(ctx, layer)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		if !present {
			return layer, nil
		}
	}
	return ocispec.Descriptor{}, fmt.Errorf("delta artifact %s lacks a separate payload layer", fixture.manifest.Digest)
}

// removeOSDeltaPayload unlinks a single blob from the test-owned artifact repository.
func removeOSDeltaPayload(ctx context.Context, fixture osDeltaFixture) error {
	if err := fixture.storage.Blobs().Delete(ctx, fixture.payload); err != nil {
		return err
	}
	present, err := fixture.storage.Blobs().Exists(ctx, fixture.payload)
	if err != nil {
		return err
	}
	if present {
		return fmt.Errorf("delta payload %s is still present", fixture.payload.Digest)
	}
	_, err = fixture.storage.Resolve(ctx, fixture.manifest.Digest.String())
	return err
}

// checkOSDeltaFallback orders the failed delta payload request before the authenticated full pull.
func checkOSDeltaFallback(ctx context.Context, fixture osDeltaFixture, full auxiliary.AuthenticatedEndpoint, since time.Time) error {
	deltaRequests, err := fixture.endpoint.Requests(ctx, fixture.delta.repository, since)
	if err != nil {
		return err
	}
	var manifest bool
	var rejectedAt float64
	for _, request := range deltaRequests {
		if request.Username != fixture.endpoint.AlternateUsername || request.Scheme != verifiedHTTPS {
			continue
		}
		manifest = manifest || request.Path == fixture.delta.manifestPath() && request.Method == http.MethodGet && successfulRegistryRequest(request)
		if request.Path == fixture.delta.layerPath() && request.Status == http.StatusNotFound && rejectedAt == 0 {
			rejectedAt = request.UnixSeconds
		}
	}
	if !manifest || rejectedAt == 0 {
		return fmt.Errorf("expected authenticated delta manifest and missing payload requests: %+v", deltaRequests)
	}
	fullRequests, err := full.Requests(ctx, fixture.target.repository, since)
	if err != nil {
		return err
	}
	for _, request := range fullRequests {
		if request.Path == fixture.target.layerPath() && request.Method == http.MethodGet && successfulRegistryRequest(request) &&
			request.Username == full.Username && request.Scheme == verifiedHTTPS && request.UnixSeconds >= rejectedAt {
			return nil
		}
	}
	return fmt.Errorf("expected full OS layer download as %s after the delta payload failed: %+v", full.Username, fullRequests)
}
