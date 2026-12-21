package registry_config_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	registryLabel        = "registry-config"
	registryScopePrefix  = registryLabel + "/"
	registryHTTPS        = string(v1beta1.Https)
	registryHTTP         = string(v1beta1.Http)
	registryPrefetchFail = "prefetch failed"
	authFile             = consts.RootContainersAuthPath
	appName              = "private-container"
	workloadBase         = "flightctl-tests/alpine:v1"
	fixtureTag           = "fixture"
	markerName           = "registry-fixture-marker"
	mountPath            = "/mnt/data"
	rootUser             = "root"
)

type registryImage struct {
	endpoint   string
	repository string
	manifest   string
	layer      string
}

type registryDeviceUpdate struct {
	apps     []v1beta1.ApplicationProviderSpec
	config   v1beta1.ConfigProviderSpec
	schedule *v1beta1.UpdateSchedule
}

var _ = Describe("Delivered registry configuration", Label(registryLabel, "agent"), func() {
	Context("Private workload pulls", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("pulls a private container and image volume, then removes the last consumer's auth", func(ctx SpecContext) {
			By("Publishing fresh workload and volume images to the existing registry store")
			image, err := publishRegistryWorkload(ctx, scope+"/app")
			Expect(err).NotTo(HaveOccurred())
			volumeRepository := scope + "/volume"
			volume, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, volumeRepository, "scratch", volumeRepository)
			Expect(err).NotTo(HaveOccurred())
			Expect(volume.layer).NotTo(Equal(image.layer), "each fixture must require its own layer download")
			for _, fixture := range []registryImage{image, volume} {
				Expect(checkPodmanImageOnVM(harness, rootUser, fixture.reference(), false)).To(Succeed())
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
			Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

			By("Checking fresh authenticated downloads, mounted data and private auth permissions")
			for _, fixture := range []registryImage{image, volume} {
				Expect(fixture.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
			}
			marker, err := runningVolumeMarker(harness, image.reference())
			Expect(err).NotTo(HaveOccurred())
			Expect(marker).To(Equal(volumeRepository))
			fileMode, err := harness.VM.RunSSH([]string{"sudo", "stat", "-c", "%U:%a", authFile}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(fileMode.String())).To(Equal("root:600"))

			By("Removing the last consumer while leaving the Repository enabled")
			Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{})).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status.Applications).To(BeEmpty())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
		})

		It("reports an ordinary pull failure without enabled repository credentials", func(ctx SpecContext) {
			By("Publishing an uncached private image and creating only a disabled Repository")
			image, err := publishRegistryWorkload(ctx, scope+"/app")
			Expect(err).NotTo(HaveOccurred())
			Expect(checkPodmanImageOnVM(harness, rootUser, image.reference(), false)).To(Succeed())
			endpoint := registry.Authenticated
			Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, "disabled-"+harness.GetTestIDFromContext(), scope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, false)).To(Succeed())
			baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			By("Rendering the workload and observing the ordinary agent prefetch failure")
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(app), registryPrefetchFail)).To(Succeed())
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
			Expect(checkPodmanImageOnVM(harness, rootUser, image.reference(), false)).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
		})
	})
})

// checkPodmanImageOnVM verifies whether an image is cached in the guest's podman storage.
func checkPodmanImageOnVM(h *e2e.Harness, user, ref string, wantPresent bool) error {
	present, err := h.PodmanImageExistsOnVM(user, ref)
	if err != nil {
		return err
	}
	if present != wantPresent {
		return fmt.Errorf("image %s in %s storage: present=%t, want %t", ref, user, present, wantPresent)
	}
	return nil
}

// checkPodmanContainersRunning verifies whether a container for the reference is running
// in the guest's podman storage.
func checkPodmanContainersRunning(h *e2e.Harness, user, ref string, wantRunning bool) error {
	ids, err := h.RunningPodmanContainerIDsOnVM(user, ref)
	if err != nil {
		return err
	}
	if running := len(ids) > 0; running != wantRunning {
		return fmt.Errorf("containers for %s in %s storage: %d running, want running=%t", ref, user, len(ids), wantRunning)
	}
	return nil
}

// enrollRegistryDevice starts the prepared guest and checks that it can apply registry configuration.
func enrollRegistryDevice(ctx context.Context, harness *e2e.Harness) (deviceID, scope string, err error) {
	if err := harness.StartAgentWithRetry(); err != nil {
		return "", "", err
	}
	deviceID, _ = harness.EnrollAndWaitForOnlineStatus()
	if err := waitForRegistryConfig(ctx, harness, deviceID); err != nil {
		return "", "", err
	}
	if err := harness.PathDoesNotExistOnDevice(authFile); err != nil {
		return "", "", err
	}
	return deviceID, registryScopePrefix + harness.GetTestIDFromContext(), nil
}

// waitForRegistryConfig waits for the agent to report registry configuration support.
func waitForRegistryConfig(ctx context.Context, h *e2e.Harness, deviceID string) error {
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := h.GetDevice(deviceID)
		if err != nil {
			return false, err
		}
		return device.Status != nil && lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported), nil
	})
	if err != nil {
		return fmt.Errorf("guest %s must report configResourcesSupported: %w", deviceID, err)
	}
	return nil
}

// waitForRegistryDeviceStatus checks each observation without dumping the device spec.
// It retains the last unmet condition for a timeout diagnostic.
func waitForRegistryDeviceStatus(ctx context.Context, h *e2e.Harness, deviceID, description string, check func(*v1beta1.Device) error) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(ctx context.Context) (bool, error) {
		resp, err := h.Client.GetDeviceWithResponse(ctx, deviceID)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		switch {
		case err != nil:
			lastErr = err
		case resp == nil:
			lastErr = fmt.Errorf("empty device response")
		case resp.JSON200 == nil:
			lastErr = fmt.Errorf("get device: HTTP %d", resp.StatusCode())
		case resp.JSON200.Status == nil:
			lastErr = fmt.Errorf("device status has not been reported")
		default:
			lastErr = check(resp.JSON200)
		}
		return lastErr == nil, nil
	})
	if err != nil {
		return fmt.Errorf("wait for %s on device %s: %w", description, deviceID, errors.Join(err, lastErr))
	}
	return nil
}

// apply assigns the fixture workload, authored configuration and any application schedule in one update.
func (u registryDeviceUpdate) apply(device *v1beta1.Device) {
	setRegistryApps(u.apps...)(device)
	e2e.SetDeviceConfig(u.config)(device)
	if u.schedule != nil {
		device.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{UpdateSchedule: u.schedule}
	}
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

// dockerRegistryAuth encodes username and password as the Docker variant of OCI repository auth.
func dockerRegistryAuth(username, password string) (*v1beta1.OciAuth, error) {
	auth := &v1beta1.OciAuth{}
	return auth, auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: username, Password: password})
}

// createOCIRegistryRepository encodes a typed OCI spec for the shared Repository helper.
func createOCIRegistryRepository(h *e2e.Harness, name string, spec v1beta1.OciRepoSpec) error {
	spec.Type = v1beta1.OciRepoSpecTypeOci
	var repositorySpec v1beta1.RepositorySpec
	if err := repositorySpec.FromOciRepoSpec(spec); err != nil {
		return err
	}
	return h.CreateRepository(repositorySpec, v1beta1.ObjectMeta{Name: &name})
}

// publishRegistryWorkload publishes a marker image that stays running for guest assertions.
func publishRegistryWorkload(ctx context.Context, repository string) (registryImage, error) {
	return publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
}

// publishRegistryImage adds one spec-specific layer and pushes via the anonymous
// endpoint. The authenticated endpoint exposes the same manifest and layers.
func publishRegistryImage(ctx context.Context, dir string, registry *auxiliary.Registry, repository, source, marker string, command ...string) (registryImage, error) {
	return publishRegistryImageWithMarker(ctx, dir, registry, repository, source, marker, "/"+markerName, command...)
}

// publishRegistryImageWithMarker puts the marker at a path retained by the target runtime.
func publishRegistryImageWithMarker(ctx context.Context, dir string, registry *auxiliary.Registry, repository, source, marker, markerPath string, command ...string) (registryImage, error) {
	tag := registry.URL + "/" + repository + ":" + fixtureTag
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte(marker), 0600); err != nil {
		return registryImage{}, err
	}
	containerfile := fmt.Sprintf("FROM %s\nCOPY %s %s\n", source, markerName, markerPath)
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
	DeferCleanup(func(cleanupCtx SpecContext) error {
		_, err := registryFixtureCommand(cleanupCtx, "podman", "image", "rm", "--ignore", tag)
		return err
	}, NodeTimeout(util.TIMEOUT))
	if _, err := registryFixtureCommand(ctx, "podman", "push", "--tls-verify=false", tag); err != nil {
		return registryImage{}, err
	}
	return trackRegistryFixture(ctx, registry, repository)
}

// trackRegistryFixture tracks an artifact published under the default fixture tag.
func trackRegistryFixture(ctx context.Context, registry *auxiliary.Registry, repository string) (registryImage, error) {
	return trackTaggedRegistryFixture(ctx, registry, repository, fixtureTag)
}

// trackTaggedRegistryFixture schedules deletion by the spec-owned tag before inspecting
// the published artifact for the exact manifest and layer digests.
func trackTaggedRegistryFixture(ctx context.Context, registry *auxiliary.Registry, repository, tag string) (registryImage, error) {
	ref := "docker://" + registry.URL + "/" + repository + ":" + tag
	DeferCleanup(removeRegistryFixture, ref, NodeTimeout(util.TIMEOUT))
	out, err := registryFixtureCommand(ctx, "skopeo", "inspect", "--tls-verify=false", "--raw", ref)
	if err != nil {
		return registryImage{}, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(out, &manifest); err != nil {
		return registryImage{}, fmt.Errorf("decode registry fixture %s: %w", ref, err)
	}
	if len(manifest.Layers) == 0 {
		return registryImage{}, fmt.Errorf("fixture image %s has no layers", ref)
	}
	layer := manifest.Layers[len(manifest.Layers)-1].Digest
	if err := layer.Validate(); err != nil {
		return registryImage{}, fmt.Errorf("invalid final layer digest for %s: %w", ref, err)
	}
	return registryImage{
		endpoint:   registry.Authenticated.HostPort,
		repository: repository,
		manifest:   digest.FromBytes(out).String(),
		layer:      layer.String(),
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

// layerPath identifies the request for the unique fixture layer.
func (i registryImage) layerPath() string {
	return "/v2/" + i.repository + "/blobs/" + i.layer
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
	layerPath := i.layerPath()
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

// removeRegistryFixture deletes the test-owned artifact through the shared backing registry.
func removeRegistryFixture(ctx SpecContext, ref string) error {
	_, err := registryFixtureCommand(ctx, "skopeo", "delete", "--tls-verify=false", ref)
	return err
}

// runningVolumeMarker reads the mount from the running container's filesystem.
func runningVolumeMarker(h *e2e.Harness, ref string) (string, error) {
	ids, err := h.RunningPodmanContainerIDsOnVM(rootUser, ref)
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("expected one running container for %s, found %d", ref, len(ids))
	}
	out, err := h.RunShellAsUserOnVM(rootUser, fmt.Sprintf(`set -eu
pid=$(podman inspect --format '{{.State.Pid}}' %s)
cat "/proc/$pid/root%s/%s"`, strconv.Quote(ids[0]), mountPath, markerName))
	return strings.TrimSpace(out), err
}
