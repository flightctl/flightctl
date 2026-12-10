package registry_config_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
)

const (
	registryLabel = "registry-config"
	authFile      = "/root/.config/containers/auth.json"
	appName       = "private-container"
	workloadBase  = "flightctl-tests/alpine:v1"
	fixtureTag    = "fixture"
	markerName    = "registry-fixture-marker"
	mountPath     = "/mnt/data"
	rootUser      = "root"
)

type registryImage struct {
	endpoint   string
	repository string
	manifest   string
	layer      string
}

var _ = Describe("Delivered registry configuration", Label(registryLabel, "agent"), func() {
	Context("Private workload pulls", func() {
		var harness *e2e.Harness
		var deviceID string
		var scope string

		BeforeEach(func(ctx SpecContext) {
			harness, deviceID, scope = enrollRegistryDevice(ctx)
		})

		It("pulls a private container and image volume, then removes the last consumer's auth", func(ctx SpecContext) {
			By("Publishing fresh workload and volume images to the existing registry store")
			image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/app", registry.URL+"/"+workloadBase, scope, "sleep", "3600")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(image.remove, registry.URL)
			volume, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/volume", "scratch", scope)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(volume.remove, registry.URL)
			for _, fixture := range []registryImage{image, volume} {
				Expect(fixture.checkAbsent(harness)).To(Succeed())
				Expect(fixture.checkFixtureCredentials(harness, registry.Authenticated)).To(Succeed())
			}
			endpoint := registry.Authenticated
			Expect(createRegistryRepository(harness, "enabled-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.ReadWrite, true)).To(Succeed())
			Expect(createRegistryRepository(harness, "disabled-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, false)).To(Succeed())

			By("Deploying both uncached references without authored registry configuration")
			mounted := v1beta1.ApplicationVolume{Name: "data"}
			Expect(mounted.FromImageMountVolumeProviderSpec(v1beta1.ImageMountVolumeProviderSpec{
				Image: v1beta1.ImageVolumeSource{Reference: volume.reference()},
				Mount: v1beta1.VolumeMount{Path: mountPath},
			})).To(Succeed())
			app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, &[]v1beta1.ApplicationVolume{mounted})
			Expect(err).NotTo(HaveOccurred())
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(app))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

			By("Checking fresh authenticated downloads, mounted data and private auth permissions")
			for _, fixture := range []registryImage{image, volume} {
				Expect(fixture.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
			}
			marker, err := runningVolumeMarker(harness, image.reference())
			Expect(err).NotTo(HaveOccurred())
			Expect(marker).To(Equal(scope))
			fileMode, err := harness.VM.RunSSH([]string{"sudo", "stat", "-c", "%U:%a", authFile}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(fileMode.String())).To(Equal("root:600"))

			By("Removing the last consumer while leaving the Repository enabled")
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps())).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status.Applications).To(BeEmpty())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
		})

		It("pulls the private launcher selected by the worker and boots the VM", Label("vm"), Serial, func(ctx SpecContext) {
			testPrivateVMLauncher(ctx, harness, deviceID, scope)
		})

		It("pulls a private Quadlet package and mounts a separate private volume artifact", func(ctx SpecContext) {
			testPrivateQuadletArtifacts(ctx, harness, deviceID, scope)
		})

		It("reports an ordinary pull failure without enabled repository credentials", func(ctx SpecContext) {
			By("Publishing an uncached private image and creating only a disabled Repository")
			image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, scope+"/app", registry.URL+"/"+workloadBase, scope, "sleep", "3600")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(image.remove, registry.URL)
			Expect(image.checkAbsent(harness)).To(Succeed())
			endpoint := registry.Authenticated
			Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, "disabled-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, false)).To(Succeed())
			baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			By("Rendering the workload and observing the ordinary agent prefetch failure")
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(app), "prefetch failed")).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			desired, err := strconv.Atoi(device.Version())
			Expect(err).NotTo(HaveOccurred())
			Expect(desired).To(BeNumerically(">", baseline))
			applied, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(applied).To(Equal(baseline))
			specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
			Expect(specValid).NotTo(BeNil())
			Expect(specValid.Status).To(Equal(v1beta1.ConditionStatusTrue))
			requests, err := endpoint.Requests(ctx, image.repository, since)
			Expect(err).NotTo(HaveOccurred())
			Expect(requests).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Method": Equal(http.MethodGet), "Path": Equal(image.manifestPath()),
				"Username": BeEmpty(), "Status": Equal(http.StatusUnauthorized),
			})))
			Expect(requests).NotTo(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Method": Equal(http.MethodGet), "Status": Equal(http.StatusOK),
			})))
			Expect(image.checkAbsent(harness)).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
		})
	})

	It("pulls a private fleet workload using the local home of the same account on each guest", Label("rootless"), func(ctx SpecContext) {
		testFleetRegistryHomes(ctx)
	})

	Context("Trust and transport", func() {
		It("pulls anonymously with a delivered CA, insecure TLS, and HTTP fallback", testRegistryTransport)
	})

	Context("Authored overrides", func() {
		It("withdraws generated registry policy when an authored drop-in is added", testAuthoredRegistryPolicy)

		DescribeTable("uses authored auth without falling back to generated credentials", Label("rootless"), testAuthoredRegistryAuth,
			Entry("from Inline config", "inline"),
			Entry("from Git config", "git"),
			Entry("from HTTP config", "http"),
		)
	})

	Context("Preparation and recovery", func() {
		It("prefetches a private workload while the update schedule holds application", testGatedRegistryPrefetch)
		It("rolls back provisional registry trust after a configuration write fails", testRegistryTrustRollback)
		It("recovers registry delivery when the enrolled agent starts reporting support", Label("legacy-agent"), testRegistryCapabilityRecovery)
	})
})

func enrollRegistryDevice(ctx SpecContext) (*e2e.Harness, string, string) {
	GinkgoHelper()
	harness := e2e.GetWorkerHarness()
	Expect(harness.StartFlightCtlAgent()).To(Succeed())
	deviceID, _ := harness.EnrollAndWaitForOnlineStatus()
	Eventually(ctx, supportsRegistryConfig).WithArguments(harness, deviceID).
		WithTimeout(util.TIMEOUT).WithPolling(util.POLLING).
		Should(BeTrue(), "the prepared guest agent must report configResourcesSupported")
	Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
	return harness, deviceID, "registry-config/" + harness.GetTestIDFromContext()
}

// supportsRegistryConfig uses the capability reported by the enrolled agent.
func supportsRegistryConfig(h *e2e.Harness, deviceID string) (bool, error) {
	device, err := h.GetDevice(deviceID)
	if err != nil {
		return false, err
	}
	return device.Status != nil && lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported), nil
}

// setRegistryApps replaces only the device's workload list.
func setRegistryApps(apps ...v1beta1.ApplicationProviderSpec) func(*v1beta1.Device) {
	if apps == nil {
		apps = []v1beta1.ApplicationProviderSpec{}
	}
	return func(device *v1beta1.Device) {
		device.Spec.Applications = &apps
	}
}

// createRegistryRepository limits a fixture credential to the spec-owned namespace.
func createRegistryRepository(h *e2e.Harness, name, scope, endpoint, username, password string, mode v1beta1.OciRepoSpecAccessMode, enabled bool) error {
	auth, err := dockerRegistryAuth(username, password)
	if err != nil {
		return err
	}
	return createOCIRegistryRepository(h, name, v1beta1.OciRepoSpec{
		Registry: endpoint, Namespace: &scope, OciAuth: auth, AccessMode: &mode, DevicePullAccess: &enabled,
	})
}

func dockerRegistryAuth(username, password string) (*v1beta1.OciAuth, error) {
	auth := &v1beta1.OciAuth{}
	return auth, auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: username, Password: password})
}

func createOCIRegistryRepository(h *e2e.Harness, name string, spec v1beta1.OciRepoSpec) error {
	spec.Type = v1beta1.OciRepoSpecTypeOci
	repo := v1beta1.Repository{ApiVersion: v1beta1.RepositoryAPIVersion, Kind: v1beta1.RepositoryKind, Metadata: v1beta1.ObjectMeta{Name: &name}}
	if err := repo.Spec.FromOciRepoSpec(spec); err != nil {
		return err
	}
	h.SetLabelsForRepositoryMetadata(&repo.Metadata, nil)
	response, err := h.Client.CreateRepositoryWithResponse(h.GetTestContext(), repo)
	if err != nil {
		return err
	}
	if response.StatusCode() != http.StatusCreated {
		return fmt.Errorf("create Repository %s: HTTP %d", name, response.StatusCode())
	}
	return nil
}

// publishRegistryImage adds one spec-specific layer and pushes via the anonymous
// endpoint. The authenticated endpoint exposes the same manifest and layers.
func publishRegistryImage(ctx context.Context, dir string, registry *auxiliary.Registry, repository, source, marker string, command ...string) (registryImage, error) {
	tag := registry.URL + "/" + repository + ":" + fixtureTag
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte(marker), 0600); err != nil {
		return registryImage{}, err
	}
	containerfile := fmt.Sprintf("FROM %s\nCOPY %s /%s\n", source, markerName, markerName)
	if len(command) > 0 {
		cmd, err := json.Marshal(command)
		if err != nil {
			return registryImage{}, err
		}
		containerfile += fmt.Sprintf("CMD %s\n", cmd)
	}
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0600); err != nil {
		return registryImage{}, err
	}
	if _, err := registryFixtureCommand(ctx, "podman", "build", "--tls-verify=false", "--tag", tag, dir); err != nil {
		return registryImage{}, err
	}
	defer func() { _, _ = registryFixtureCommand(ctx, "podman", "image", "rm", tag) }()
	if _, err := registryFixtureCommand(ctx, "podman", "push", "--tls-verify=false", tag); err != nil {
		return registryImage{}, err
	}
	return readRegistryFixture(ctx, registry, repository)
}

func readRegistryFixture(ctx context.Context, registry *auxiliary.Registry, repository string) (registryImage, error) {
	out, err := registryFixtureCommand(ctx, "skopeo", "inspect", "--tls-verify=false", "--raw", "docker://"+registry.URL+"/"+repository+":"+fixtureTag)
	if err != nil {
		return registryImage{}, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(out, &manifest); err != nil {
		return registryImage{}, err
	}
	if len(manifest.Layers) == 0 {
		return registryImage{}, fmt.Errorf("fixture image %s has no layers", repository)
	}
	return registryImage{
		endpoint:   registry.Authenticated.HostPort,
		repository: repository,
		manifest:   digest.FromBytes(out).String(),
		layer:      manifest.Layers[len(manifest.Layers)-1].Digest.String(),
	}, nil
}

// registryFixtureCommand runs host-side tooling for the disposable OCI content.
func registryFixtureCommand(ctx context.Context, command string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, command, args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", command, args[0], err, out)
	}
	return out, nil
}

// reference addresses the immutable image through the selected endpoint.
func (i registryImage) reference() string {
	return i.endpoint + "/" + i.repository + "@" + i.manifest
}

// manifestPath identifies the immutable manifest request in the proxy log.
func (i registryImage) manifestPath() string {
	return "/v2/" + i.repository + "/manifests/" + i.manifest
}

// checkAbsent distinguishes an absent image from failures querying Podman storage.
func (i registryImage) checkAbsent(h *e2e.Harness) error {
	return i.checkAbsentAsUser(h, rootUser)
}

func (i registryImage) checkAbsentAsUser(h *e2e.Harness, user string) error {
	_, err := h.RunShellAsUserOnVM(user, fmt.Sprintf("rc=0; podman image exists '%s' || rc=$?; test \"$rc\" -eq 1", i.reference()))
	return err
}

// checkFixtureCredentials verifies both principals against the exact private manifest before the observation window.
func (i registryImage) checkFixtureCredentials(h *e2e.Harness, endpoint auxiliary.AuthenticatedEndpoint) error {
	for _, principal := range [][2]string{{endpoint.Username, endpoint.Password}, {endpoint.AlternateUsername, endpoint.AlternatePassword}} {
		if _, err := h.ResolveImageWithCredentials(i.endpoint, i.repository, i.manifest, principal[0], principal[1]); err != nil {
			return fmt.Errorf("verify fixture principal %s: %w", principal[0], err)
		}
	}
	return nil
}

// checkPull requires the spec-specific layer as well as the manifest. Registry
// validation and image metadata resolution alone do not acquire the layer.
func (i registryImage) checkPull(ctx context.Context, endpoint auxiliary.RegistryEndpoint, since time.Time, username, scheme string) error {
	requests, err := endpoint.Requests(ctx, i.repository, since)
	if err != nil {
		return err
	}
	layerPath := "/v2/" + i.repository + "/blobs/" + i.layer
	var manifest, layer bool
	for _, request := range requests {
		if request.Method != http.MethodGet || request.Status != http.StatusOK {
			continue
		}
		if request.Path != i.manifestPath() && request.Path != layerPath {
			continue
		}
		if request.Username != username || request.Scheme != scheme {
			return fmt.Errorf("unexpected principal or scheme for %s: %+v", i.reference(), request)
		}
		manifest = manifest || request.Path == i.manifestPath()
		layer = layer || request.Path == layerPath
	}
	if !manifest || !layer {
		return fmt.Errorf("expected manifest and fixture layer GET as %s for %s; observed %+v", username, i.reference(), requests)
	}
	return nil
}

// remove deletes this spec's manifest through the shared backing registry.
func (i registryImage) remove(ctx SpecContext, backend string) error {
	_, err := registryFixtureCommand(ctx, "skopeo", "delete", "--tls-verify=false", "docker://"+backend+"/"+i.repository+"@"+i.manifest)
	return err
}

// runningVolumeMarker reads the mount from the running container's filesystem.
func runningVolumeMarker(h *e2e.Harness, ref string) (string, error) {
	out, err := h.RunShellAsUserOnVM(rootUser, fmt.Sprintf(`set -eu
id=$(podman ps --filter 'ancestor=%s' --format '{{.ID}}')
pid=$(podman inspect --format '{{.State.Pid}}' "$id")
cat "/proc/$pid/root%s/%s"`, ref, mountPath, markerName))
	return strings.TrimSpace(out), err
}
