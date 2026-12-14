package registry_config_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/container"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	osRegistryDescribe = "OS updates with registry configuration"
	osRegistryMarker   = "/usr/share/" + markerName
	osStageHook        = "/etc/flightctl/hooks.d/beforerebooting/registry-stage.yaml"
	verifiedHTTPS      = "https"
)

type osRegistryState struct {
	version int
	bootID  string
	ref     string
	digest  string
}

type osRegistryUpdate struct {
	ref     string
	configs []v1beta1.ConfigProviderSpec
}

type osRegistryRender struct {
	version int
	delta   string
}

var _ = Describe(osRegistryDescribe, Label(registryLabel, "agent", "os", "vm", "slow", "standalone"), func() {
	var harness *e2e.Harness
	var deviceID, scope string
	var before osRegistryState

	BeforeEach(func(ctx SpecContext) {
		harness = e2e.GetWorkerHarness()
		var err error
		deviceID, scope, before, err = enrollOSRegistryDevice(ctx, harness, false)
		Expect(err).NotTo(HaveOccurred())
	})

	It("When a private OS image is selected it should authenticate and boot it using the Repository credential", func(ctx SpecContext) {
		By("Delivering credentials for an uncached bootable image with no authored OS auth")
		endpoint := registry.Authenticated
		image, err := publishOSRegistryImage(ctx, harness, scope+"/os-full", endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		Expect(probeRegistry(ctx, harness, verifiedHTTPS+"://"+endpoint.HostPort, 0, http.StatusUnauthorized)).To(Succeed())
		Expect(createPrivateOSRepository(harness, "os-full", scope, endpoint)).To(Succeed())
		probe, stagePath, err := osRegistryStageProbe(harness)
		Expect(err).NotTo(HaveOccurred())

		By("Checking the private download and the staged and activated OS identity")
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{image.reference(), []v1beta1.ConfigProviderSpec{probe}}.apply)).To(Succeed())
		render, err := waitForOSRegistryRender(ctx, harness, deviceID, image.reference(), before.version, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(render.delta).To(BeEmpty())
		after, err := waitForOSRegistryBoot(ctx, harness, deviceID, image.reference(), image.manifest, render.version, before.bootID)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, verifiedHTTPS)).To(Succeed())
		Expect(checkOSRegistryStage(ctx, harness, stagePath, before, after)).To(Succeed())
	})

	It("When an anonymous OS registry uses a custom CA it should download with delivered trust and verification enabled", func(ctx SpecContext) {
		By("Checking that the agent cannot pull from an anonymous endpoint with an untrusted certificate")
		endpoint, err := registry.StartAnonymousEndpoint(ctx, true)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(endpoint.Terminate)
		Expect(harness.PathDoesNotExistOnDevice(registryCAPath(endpoint.HostPort))).To(Succeed())
		url := verifiedHTTPS + "://" + endpoint.HostPort
		Expect(probeRegistry(ctx, harness, url, curlCertificateVerifyError, 0)).To(Succeed())
		Expect(probeRegistry(ctx, harness, url, 0, http.StatusOK, "--insecure")).To(Succeed())
		control, err := publishOSRegistryImage(ctx, harness, scope+"/os-untrusted", endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		journalSince, err := harness.JournalSinceFromPrimaryVM()
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{ref: control.reference()}.apply)).To(Succeed())
		render, err := waitForOSRegistryRender(ctx, harness, deviceID, control.reference(), before.version, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForOSRegistryFailure(ctx, harness, deviceID, render.version, before)).To(Succeed())
		Expect(checkOSRegistryTrustFailure(harness, journalSince, control.reference())).To(Succeed())
		requests, err := endpoint.Requests(ctx, control.repository, since)
		Expect(err).NotTo(HaveOccurred())
		for _, request := range requests {
			Expect(request.Path == control.layerPath() && successfulRegistryRequest(request)).To(BeFalse(), "unexpected layer download: %+v", request)
		}

		By("Delivering only the CA and pulling another uncached OS target over verified HTTPS")
		Expect(harness.StopFlightCtlAgent()).To(Succeed())
		image, err := publishOSRegistryImage(ctx, harness, scope+"/os-trusted", endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOCIRegistryRepository(harness, "os-ca-"+harness.GetTestIDFromContext(), v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Namespace: &scope, AccessMode: lo.ToPtr(v1beta1.Read),
			CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(endpoint.CA)), Scheme: lo.ToPtr(v1beta1.Https),
			SkipServerVerification: lo.ToPtr(false), DevicePullAccess: lo.ToPtr(true),
		})).To(Succeed())
		Expect(harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{ref: image.reference()}.apply)).To(Succeed())
		render, err = waitForOSRegistryRender(ctx, harness, deviceID, image.reference(), render.version, false)
		Expect(err).NotTo(HaveOccurred())
		since = time.Now()
		Expect(harness.StartFlightCtlAgent()).To(Succeed())
		_, err = waitForOSRegistryBoot(ctx, harness, deviceID, image.reference(), image.manifest, render.version, before.bootID)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, "", verifiedHTTPS)).To(Succeed())
		Expect(checkDeliveredRegistryCA(ctx, harness, endpoint)).To(Succeed())
		Expect(harness.PathDoesNotExistOnDevice(consts.OSTreeAuthPath)).To(Succeed())
		Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())
	})

	It("When OS auth is authored it should preserve it and reject stale credentials without generated fallback", func(ctx SpecContext) {
		const configName = "os-auth"
		endpoint := registry.Authenticated
		image, err := publishOSRegistryImage(ctx, harness, scope+"/os-auth-valid", endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		stale, err := publishOSRegistryImage(ctx, harness, scope+"/os-auth-stale", endpoint.HostPort)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		Expect(stale.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		Expect(createPrivateOSRepository(harness, configName, scope, endpoint)).To(Succeed())
		authScope := endpoint.HostPort + "/" + scope
		validAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, endpoint.AlternatePassword)
		validConfig, err := util.BuildInlineConfigSpec(configName, consts.OSTreeAuthPath, validAuth, rootUser)
		Expect(err).NotTo(HaveOccurred())
		invalidAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, "wrong-"+endpoint.AlternatePassword)
		invalidConfig, err := util.BuildInlineConfigSpec(configName, consts.OSTreeAuthPath, invalidAuth, rootUser)
		Expect(err).NotTo(HaveOccurred())

		By("Using the authored principal and keeping the file bytes unchanged")
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{image.reference(), []v1beta1.ConfigProviderSpec{validConfig}}.apply)).To(Succeed())
		render, err := waitForOSRegistryRender(ctx, harness, deviceID, image.reference(), before.version, false)
		Expect(err).NotTo(HaveOccurred())
		after, err := waitForOSRegistryBoot(ctx, harness, deviceID, image.reference(), image.manifest, render.version, before.bootID)
		Expect(err).NotTo(HaveOccurred())
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.AlternateUsername, verifiedHTTPS)).To(Succeed())
		authDigest, err := guestFileSHA256(ctx, harness, consts.OSTreeAuthPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(authDigest).To(Equal(digest.FromString(validAuth).Encoded()), "authored OS auth bytes changed")

		By("Rejecting stale authored auth without attempting the working Repository credential")
		since = time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, osRegistryUpdate{stale.reference(), []v1beta1.ConfigProviderSpec{invalidConfig}}.apply)).To(Succeed())
		render, err = waitForOSRegistryRender(ctx, harness, deviceID, stale.reference(), after.version, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(waitForOSRegistryFailure(ctx, harness, deviceID, render.version, after)).To(Succeed())
		requests, err := endpoint.Requests(ctx, stale.repository, since)
		Expect(err).NotTo(HaveOccurred())
		var rejected bool
		for _, request := range requests {
			rejected = rejected || request.Path == stale.manifestPath() && request.Status == http.StatusUnauthorized && request.Username == endpoint.AlternateUsername
			Expect(request.Username).NotTo(Equal(endpoint.Username), "unexpected generated credential attempt: %+v", request)
			Expect(successfulRegistryRequest(request)).To(BeFalse(), "unexpected successful registry request: %+v", request)
		}
		Expect(rejected).To(BeTrue(), "expected the registry to reject stale authored auth for the target manifest")
	})
})

// enrollOSRegistryDevice establishes the booted OS and applied version before an update.
func enrollOSRegistryDevice(ctx SpecContext, harness *e2e.Harness, requireDelta bool) (string, string, osRegistryState, error) {
	deviceID, scope, err := enrollRegistryDevice(ctx, harness)
	if err != nil {
		return "", "", osRegistryState{}, err
	}
	if err := harness.PathDoesNotExistOnDevice(consts.OSTreeAuthPath); err != nil {
		return "", "", osRegistryState{}, err
	}
	if _, err := readOSRegistryBootc(ctx, harness); err != nil {
		return "", "", osRegistryState{}, fmt.Errorf("read initial bootc deployment: %w", err)
	}
	var state osRegistryState
	var lastStateErr error
	err = wait.PollUntilContextTimeout(ctx, util.POLLING, util.TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := harness.GetDevice(deviceID)
		if err != nil {
			return false, err
		}
		state, lastStateErr = osRegistryStateFromDevice(device)
		if lastStateErr != nil {
			return false, nil
		}
		if requireDelta && (!lo.FromPtr(device.Status.SystemInfo.DeltaEligible) || lo.FromPtr(device.Status.SystemInfo.BootcVersion) == "") {
			return false, nil
		}
		return device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate, nil
	})
	if err != nil {
		return "", "", osRegistryState{}, fmt.Errorf("wait for a settled bootc device (require delta support: %t): %w", requireDelta, errors.Join(err, lastStateErr))
	}
	return deviceID, scope, state, nil
}

// osRegistryStateFromDevice reads only the public OS identity and applied version.
func osRegistryStateFromDevice(device *v1beta1.Device) (osRegistryState, error) {
	if device.Status == nil {
		return osRegistryState{}, fmt.Errorf("OS device status has not been reported")
	}
	version, err := e2e.GetRenderedVersion(device)
	if err != nil {
		return osRegistryState{}, err
	}
	state := osRegistryState{version, device.Status.SystemInfo.BootID, device.Status.Os.Image, device.Status.Os.ImageDigest}
	if state.ref == "" || state.digest == "" || state.bootID == "" {
		return osRegistryState{}, fmt.Errorf("OS reference, digest and boot ID must be reported")
	}
	return state, nil
}

// apply assigns an OS image through desired state; delta hints come from rendering.
func (u osRegistryUpdate) apply(device *v1beta1.Device) {
	if device.Spec == nil {
		device.Spec = &v1beta1.DeviceSpec{}
	}
	device.Spec.Os = &v1beta1.DeviceOsSpec{Image: u.ref}
	if len(u.configs) > 0 {
		e2e.SetDeviceConfig(u.configs...)(device)
	}
}

// publishOSRegistryImage adds a unique layer under /usr while retaining the bootable base.
func publishOSRegistryImage(ctx SpecContext, harness *e2e.Harness, repository, endpoint string) (registryImage, error) {
	source := registry.URL + "/" + util.DeviceImageRegistryPath + ":" + util.DeviceTags.V2
	image, err := publishRegistryImageWithMarker(ctx, GinkgoT().TempDir(), registry, repository, source, repository, osRegistryMarker)
	if err != nil {
		return registryImage{}, err
	}
	image.endpoint = endpoint
	present, err := harness.PodmanImageExistsOnVM(rootUser, image.reference())
	if err != nil {
		return registryImage{}, err
	}
	if present {
		return registryImage{}, fmt.Errorf("OS fixture %s is already in the guest image store", image.reference())
	}
	status, err := readOSRegistryBootc(ctx, harness)
	if err != nil {
		return registryImage{}, err
	}
	for _, deployment := range []container.ImageStatus{status.Status.Booted, status.Status.Staged, status.Status.Rollback} {
		if deployment.Image.ImageDigest == image.manifest {
			return registryImage{}, fmt.Errorf("OS fixture %s is already in a bootc deployment", image.reference())
		}
	}
	return image, nil
}

// createPrivateOSRepository supplies verified TLS and the full-image credential.
func createPrivateOSRepository(harness *e2e.Harness, name, scope string, endpoint auxiliary.AuthenticatedEndpoint) error {
	ca, err := infra.DeltaWorkerRegistryCACert()
	if err != nil {
		return err
	}
	auth, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
	if err != nil {
		return err
	}
	return createOCIRegistryRepository(harness, name+"-"+harness.GetTestIDFromContext(), v1beta1.OciRepoSpec{
		Registry: endpoint.HostPort, Namespace: &scope, OciAuth: auth, AccessMode: lo.ToPtr(v1beta1.Read),
		CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(ca)), DevicePullAccess: lo.ToPtr(true),
	})
}

// waitForOSRegistryRender selects the exact new target without logging rendered credentials.
func waitForOSRegistryRender(ctx context.Context, harness *e2e.Harness, deviceID, ref string, after int, wantDelta bool) (osRegistryRender, error) {
	var rendered osRegistryRender
	var lastVersionErr error
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.LONG_TIMEOUT, true, func(ctx context.Context) (bool, error) {
		resp, err := harness.Client.GetRenderedDeviceWithResponse(ctx, deviceID, nil)
		if err != nil {
			return false, fmt.Errorf("get rendered OS update: %w", err)
		}
		if resp.JSON200 == nil || resp.JSON200.Spec == nil || resp.JSON200.Spec.Os == nil || resp.JSON200.Spec.Os.Image != ref {
			return false, nil
		}
		var version int
		version, lastVersionErr = strconv.Atoi(resp.JSON200.Version())
		if lastVersionErr != nil || version <= after {
			return false, nil
		}
		rendered = osRegistryRender{version, lo.FromPtr(resp.JSON200.Spec.Os.DeltaImage)}
		return (rendered.delta != "") == wantDelta, nil
	})
	if err != nil {
		return osRegistryRender{}, fmt.Errorf("wait for rendered OS target %s after version %d (delta expected: %t): %w", ref, after, wantDelta, errors.Join(err, lastVersionErr))
	}
	return rendered, nil
}

// waitForOSRegistryBoot polls the applied identity without logging resource diffs containing authored auth.
func waitForOSRegistryBoot(ctx context.Context, harness *e2e.Harness, deviceID, ref, imageDigest string, version int, priorBootID string) (osRegistryState, error) {
	var after osRegistryState
	var lastStateErr error
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.LONG_TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := harness.GetDevice(deviceID)
		if err != nil {
			return false, err
		}
		state, err := osRegistryStateFromDevice(device)
		lastStateErr = err
		if err != nil {
			return false, nil
		}
		after = state
		return after.version == version && after.bootID != priorBootID && after.ref == ref && after.digest == imageDigest &&
			device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate, nil
	})
	if err != nil {
		return after, fmt.Errorf("wait for OS %s at rendered version %d after boot %s (last state: %+v): %w", ref, version, priorBootID, after, errors.Join(err, lastStateErr))
	}
	return after, nil
}

// waitForOSRegistryFailure requires prefetch to fail while retaining the previous OS.
func waitForOSRegistryFailure(ctx context.Context, harness *e2e.Harness, deviceID string, version int, before osRegistryState) error {
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.LONG_TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := harness.GetDevice(deviceID)
		if err != nil || device.Status == nil || device.Version() != strconv.Itoa(version) {
			return false, err
		}
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		if condition == nil || condition.Status != v1beta1.ConditionStatusFalse || condition.Reason != string(v1beta1.UpdateStateError) ||
			!strings.Contains(condition.Message, "prefetch failed") {
			return false, nil
		}
		state, err := osRegistryStateFromDevice(device)
		if err != nil {
			return false, err
		}
		if state != before {
			return false, fmt.Errorf("failed OS update changed the booted OS or applied version: %+v", state)
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("wait for OS update %d to fail prefetch: %w", version, err)
	}
	return nil
}

// checkOSRegistryTrustFailure reads the native pull error, which the status condition summarizes.
func checkOSRegistryTrustFailure(harness *e2e.Harness, since, ref string) error {
	logs, err := harness.ReadPrimaryVMAgentLogs(since, util.FLIGHTCTL_AGENT_SERVICE)
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, ref) && strings.Contains(line, "certificate signed by unknown authority") {
			return nil
		}
	}
	return fmt.Errorf("OS pull for %s did not report the expected certificate verification error", ref)
}

// osRegistryStageProbe records the staged deployment immediately before reboot.
func osRegistryStageProbe(harness *e2e.Harness) (v1beta1.ConfigProviderSpec, string, error) {
	path := "/var/tmp/registry-os-stage-" + harness.GetTestIDFromContext()
	command := fmt.Sprintf("/usr/bin/bash -c '{ /usr/bin/cat /proc/sys/kernel/random/boot_id && /usr/bin/bootc status --json; } > %s'", path)
	config, err := util.BuildInlineConfigSpec("registry-stage-probe", osStageHook, fmt.Sprintf("- run: %q\n", command), rootUser)
	return config, path, err
}

// readOSRegistryBootc decodes the live bootc status.
func readOSRegistryBootc(ctx context.Context, harness *e2e.Harness) (container.BootcHost, error) {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "bootc", "status", "--json"}, nil)
	if err != nil {
		return container.BootcHost{}, err
	}
	var status container.BootcHost
	err = json.Unmarshal(out.Bytes(), &status)
	return status, err
}

// checkOSRegistryStage checks the recorded switch and the live deployment after reboot.
func checkOSRegistryStage(ctx context.Context, harness *e2e.Harness, path string, before, after osRegistryState) error {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", path}, nil)
	if err != nil {
		return err
	}
	bootID, snapshot, _ := strings.Cut(out.String(), "\n")
	if bootID != before.bootID {
		return fmt.Errorf("pre-reboot probe observed boot ID %q, want %q", bootID, before.bootID)
	}
	var staged container.BootcHost
	if err := json.Unmarshal([]byte(snapshot), &staged); err != nil {
		return err
	}
	if staged.GetBootedImage() != before.ref || staged.GetBootedImageDigest() != before.digest ||
		staged.GetStagedImage() != after.ref || staged.Status.Staged.Image.ImageDigest != after.digest {
		return fmt.Errorf("bootc before reboot: want booted %s (%s) and staged %s (%s), got booted %s (%s) and staged %s (%s)",
			before.ref, before.digest, after.ref, after.digest, staged.GetBootedImage(), staged.GetBootedImageDigest(), staged.GetStagedImage(), staged.Status.Staged.Image.ImageDigest)
	}
	booted, err := readOSRegistryBootc(ctx, harness)
	if err != nil {
		return err
	}
	if booted.GetBootedImage() != after.ref || booted.GetBootedImageDigest() != after.digest {
		return fmt.Errorf("bootc booted %s (%s), want %s (%s)", booted.GetBootedImage(), booted.GetBootedImageDigest(), after.ref, after.digest)
	}
	return nil
}

// successfulRegistryRequest distinguishes successful downloads from challenge or error responses.
func successfulRegistryRequest(request auxiliary.RegistryRequest) bool {
	return request.Status >= http.StatusOK && request.Status < http.StatusMultipleChoices
}
