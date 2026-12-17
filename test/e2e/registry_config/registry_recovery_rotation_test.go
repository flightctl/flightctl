package registry_config_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	rotationAppName = "rotation-app"
	offlineAppName  = "offline-app"
	trustAppName    = "trust-app"

	// fanoutQuietWindow bounds how long unaffected devices are observed after a Repository change.
	fanoutQuietWindow = 30 * time.Second
	// windowReadTimeout bounds each device read inside an observation window.
	windowReadTimeout = 5 * time.Second
	// recoveryTestIDLabel matches the harness cleanup label so replaced Repositories are still reaped.
	recoveryTestIDLabel = "test-id"
)

var _ = Describe("Repository change recovery", Label(registryLabel, "agent"), func() {
	Context("Credential rotation fan-out", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When a Repository credential is rotated it should re-render only affected consumers and recover pulls", Label("slow"), func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			rotateScope := scope + "/rotate"
			otherScope := scope + "/other"

			By("Enrolling two more devices, one on a separate endpoint")
			second, deviceB, err := enrollSecondaryRegistryDevice(ctx, secondaryWorkerID(1))
			Expect(err).NotTo(HaveOccurred())
			third, deviceC, err := enrollSecondaryRegistryDevice(ctx, secondaryWorkerID(2))
			Expect(err).NotTo(HaveOccurred())
			private, err := registry.StartPrivateTLSListener(ctx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(private.Terminate)

			By("Publishing an uncached workload for each device")
			endpoint := registry.Authenticated
			imageA, err := publishRegistryWorkload(ctx, rotateScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			imageB, err := publishRegistryWorkload(ctx, otherScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			imageC, err := publishRegistryWorkload(ctx, scope+"/unrelated/app")
			Expect(err).NotTo(HaveOccurred())
			imageC.endpoint = private.HostPort
			guests := []struct {
				harness  *e2e.Harness
				deviceID string
				image    registryImage
			}{{harness, deviceID, imageA}, {second, deviceB, imageB}, {third, deviceC, imageC}}
			for _, guest := range guests {
				Expect(guest.harness.PodmanImageExistsOnVM(rootUser, guest.image.reference())).To(BeFalse())
			}
			Expect(imageA.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(imageC.checkFixtureCredentials(harness, private.AuthenticatedEndpoint)).To(Succeed())

			By("Selecting scoped credentials on the two endpoints")
			Expect(createRegistryRepository(harness, "rotate-"+testID, rotateScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
			Expect(createRegistryRepository(harness, "other-"+testID, otherScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())
			authC, err := dockerRegistryAuth(private.AlternateUsername, private.AlternatePassword)
			Expect(err).NotTo(HaveOccurred())
			Expect(createOCIRegistryRepository(harness, "unrelated-"+testID, v1beta1.OciRepoSpec{
				Registry: private.HostPort, Namespace: &scope, OciAuth: authC, AccessMode: lo.ToPtr(v1beta1.Read),
				Scheme: lo.ToPtr(v1beta1.Https), SkipServerVerification: lo.ToPtr(false),
				CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(private.CA)), DevicePullAccess: lo.ToPtr(true),
			})).To(Succeed())

			By("Deploying each workload and capturing the rendered-version baselines")
			appA, err := e2e.NewContainerApplicationSpec(rotationAppName, imageA.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appB, err := e2e.NewContainerApplicationSpec(rotationAppName, imageB.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appC, err := e2e.NewContainerApplicationSpec(rotationAppName, imageC.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{appA})).To(Succeed())
			Expect(second.SetDeviceApplications(deviceB, &[]v1beta1.ApplicationProviderSpec{appB})).To(Succeed())
			Expect(third.SetDeviceApplications(deviceC, &[]v1beta1.ApplicationProviderSpec{appC})).To(Succeed())
			for _, guest := range guests {
				Expect(guest.harness.WaitForApplicationStatus(guest.deviceID, rotationAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			}
			baselineA, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			baselineB, err := second.GetCurrentDeviceRenderedVersion(deviceB)
			Expect(err).NotTo(HaveOccurred())
			baselineC, err := third.GetCurrentDeviceRenderedVersion(deviceC)
			Expect(err).NotTo(HaveOccurred())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			authoredA, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())

			By("Rotating only the shared-endpoint credential")
			since := time.Now()
			Expect(replaceRegistryRepository(harness, "rotate-"+testID, rotateScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())

			By("Verifying the affected consumer renders the rotated credential and recovers its pull")
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the rotated credential to render", registryRenderAdvanced(baselineA))).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authoredA), "the authored workload must not change")
			rotatedA, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(removeGuestImage(ctx, harness, imageA.reference())).To(Succeed())
			Expect(waitForPull(ctx, endpoint.RegistryEndpoint, imageA, since, endpoint.AlternateUsername)).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, rotationAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

			By("Verifying unaffected consumers keep their rendered versions and credentials")
			Expect(assertRenderedVersionStays(ctx, second, deviceB, baselineB, fanoutQuietWindow)).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, third, deviceC, baselineC, fanoutQuietWindow)).To(Succeed())
			Expect(noSuccessfulPulls(ctx, endpoint.RegistryEndpoint, imageB.repository, since)).To(Succeed())
			Expect(noSuccessfulPulls(ctx, private.RegistryEndpoint, imageC.repository, since)).To(Succeed())

			By("Changing only Repository metadata")
			rotatedAuth, err := dockerRegistryAuth(endpoint.AlternateUsername, endpoint.AlternatePassword)
			Expect(err).NotTo(HaveOccurred())
			Expect(replaceOCIRegistryRepository(harness, "rotate-"+testID, v1beta1.OciRepoSpec{
				Registry: endpoint.HostPort, Namespace: &rotateScope, OciAuth: rotatedAuth,
				AccessMode: lo.ToPtr(v1beta1.Read), DevicePullAccess: lo.ToPtr(true),
			}, map[string]string{"recovery-rotated": testID})).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, harness, deviceID, rotatedA, fanoutQuietWindow)).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, second, deviceB, baselineB, fanoutQuietWindow)).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, third, deviceC, baselineC, fanoutQuietWindow)).To(Succeed())
		})
	})

	Context("Credential rotation recovery", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When an invalid credential is replaced while the device is offline it should recover after reconnecting", func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			offlineScope := scope + "/offline"

			By("Publishing an uncached workload and selecting an invalid credential")
			endpoint := registry.Authenticated
			image, err := publishRegistryWorkload(ctx, offlineScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
			Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, "invalid-"+testID, offlineScope, endpoint.HostPort, endpoint.Username, "wrong-"+endpoint.Password, v1beta1.Read, true)).To(Succeed())
			app, err := e2e.NewContainerApplicationSpec(offlineAppName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			By("Observing the ordinary prefetch failure with the invalid credential")
			baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(app), registryPrefetchFail)).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			authored, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			applied, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(applied).To(Equal(baseline), "the failed update must retain the applied version")
			requests, err := endpoint.Requests(ctx, image.repository, since)
			Expect(err).NotTo(HaveOccurred())
			Expect(requests).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"Method": Equal(http.MethodGet), "Path": Equal(image.manifestPath()),
				"Username": Equal(endpoint.Username), "Status": Equal(http.StatusUnauthorized),
			})))
			Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())

			By("Replacing the credential while the device is offline")
			Expect(harness.StopFlightCtlAgent()).To(Succeed())
			rotated := time.Now()
			Expect(replaceRegistryRepository(harness, "invalid-"+testID, offlineScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())

			By("Reconnecting and verifying recovery without workload edits")
			Expect(harness.StartFlightCtlAgent()).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the offline rotation to recover", registryRenderAdvanced(baseline))).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authored), "the authored workload must not change")
			Expect(harness.WaitForApplicationStatus(deviceID, offlineAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, rotated, endpoint.AlternateUsername, registryHTTPS)).To(Succeed())
		})
	})

	Context("Trust rotation", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When a shared CA-only contributor is rotated it should restore TLS for every endpoint consumer", Label("slow"), func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			caScope := scope + "/ca"

			By("Starting a private TLS endpoint and preparing an unrelated trust anchor")
			private, err := registry.StartPrivateTLSListener(ctx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(private.Terminate)
			staleAnchor, err := registry.StartAnonymousEndpoint(ctx, true)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(staleAnchor.Terminate)

			second, deviceB, err := enrollSecondaryRegistryDevice(ctx, secondaryWorkerID(1))
			Expect(err).NotTo(HaveOccurred())

			By("Publishing uncached workloads with repository-path credentials")
			repoA := caScope + "/app"
			repoB := caScope + "/other"
			imageA, err := publishRegistryWorkload(ctx, repoA)
			Expect(err).NotTo(HaveOccurred())
			imageB, err := publishRegistryWorkload(ctx, repoB)
			Expect(err).NotTo(HaveOccurred())
			imageA.endpoint = private.HostPort
			imageB.endpoint = private.HostPort
			Expect(harness.PodmanImageExistsOnVM(rootUser, imageA.reference())).To(BeFalse())
			Expect(second.PodmanImageExistsOnVM(rootUser, imageB.reference())).To(BeFalse())
			Expect(imageA.checkFixtureCredentials(harness, private.AuthenticatedEndpoint)).To(Succeed())
			Expect(imageB.checkFixtureCredentials(second, private.AuthenticatedEndpoint)).To(Succeed())

			By("Delivering a stale CA-only contributor alongside per-path credentials")
			authA, err := dockerRegistryAuth(private.Username, private.Password)
			Expect(err).NotTo(HaveOccurred())
			authB, err := dockerRegistryAuth(private.AlternateUsername, private.AlternatePassword)
			Expect(err).NotTo(HaveOccurred())
			Expect(createOCIRegistryRepository(harness, "ca-stale-"+testID, caOnlyRepoSpec(private.HostPort, staleAnchor.CA))).To(Succeed())
			Expect(createOCIRegistryRepository(harness, "ca-cred-a-"+testID, v1beta1.OciRepoSpec{
				Registry: private.HostPort, Repository: &repoA, OciAuth: authA, AccessMode: lo.ToPtr(v1beta1.Read),
				DevicePullAccess: lo.ToPtr(true),
			})).To(Succeed())
			Expect(createOCIRegistryRepository(harness, "ca-cred-b-"+testID, v1beta1.OciRepoSpec{
				Registry: private.HostPort, Repository: &repoB, OciAuth: authB, AccessMode: lo.ToPtr(v1beta1.Read),
				DevicePullAccess: lo.ToPtr(true),
			})).To(Succeed())

			By("Confirming fresh pulls fail while the stale trust is delivered")
			baselineA, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			baselineB, err := second.GetCurrentDeviceRenderedVersion(deviceB)
			Expect(err).NotTo(HaveOccurred())
			failed := time.Now()
			appA, err := e2e.NewContainerApplicationSpec(trustAppName, imageA.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appB, err := e2e.NewContainerApplicationSpec(trustAppName, imageB.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(appA), registryPrefetchFail)).To(Succeed())
			// Assign without waiting for the update: the stale-trust prefetch failure is
			// expected, and SetDeviceApplications would treat it as a terminal failure.
			Expect(second.UpdateDeviceWithRetries(deviceB, setRegistryApps(appB))).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, second, deviceB, "the stale trust to fail the private pull", registryPrefetchFailure(baselineB))).To(Succeed())
			Expect(noSuccessfulPulls(ctx, private.RegistryEndpoint, repoA, failed)).To(Succeed())
			Expect(noSuccessfulPulls(ctx, private.RegistryEndpoint, repoB, failed)).To(Succeed())

			By("Rotating only the CA contributor")
			rotated := time.Now()
			Expect(replaceOCIRegistryRepository(harness, "ca-stale-"+testID, caOnlyRepoSpec(private.HostPort, private.CA), nil)).To(Succeed())

			By("Verifying TLS recovery for both consumers with their own credentials")
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the rotated trust to recover the first device", registryRenderAdvanced(baselineA))).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, second, deviceB, "the rotated trust to recover the second device", registryRenderAdvanced(baselineB))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, trustAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(second.WaitForApplicationStatus(deviceB, trustAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(imageA.checkPull(ctx, private.RegistryEndpoint, rotated, private.Username, registryHTTPS)).To(Succeed())
			Expect(imageB.checkPull(ctx, private.RegistryEndpoint, rotated, private.AlternateUsername, registryHTTPS)).To(Succeed())
			delivered := auxiliary.AnonymousEndpoint{RegistryEndpoint: private.RegistryEndpoint, CA: private.CA}
			Expect(checkDeliveredRegistryCA(ctx, harness, delivered)).To(Succeed())
			Expect(checkDeliveredRegistryCA(ctx, second, delivered)).To(Succeed())
		})
	})
})

// secondaryWorkerID derives a VM pool worker ID that cannot collide with the suite's per-process worker.
func secondaryWorkerID(index int) int {
	return GinkgoParallelProcess()*100 + index
}

// authoredDeviceSpecJSON renders the device's authored spec so Repository changes
// can be checked for leaving the workload untouched. Rendered version annotations
// advance on delivery changes; the authored spec must not.
func authoredDeviceSpecJSON(device *v1beta1.Device) (string, error) {
	if device == nil || device.Spec == nil {
		return "", fmt.Errorf("device has no authored spec")
	}
	data, err := json.Marshal(device.Spec)
	if err != nil {
		return "", fmt.Errorf("marshal authored device spec: %w", err)
	}
	return string(data), nil
}

// enrollSecondaryRegistryDevice enrolls an additional pool-VM device that reports registry configuration support.
// The returned harness is cleaned up with its VM released when the spec finishes.
func enrollSecondaryRegistryDevice(ctx context.Context, workerID int) (*e2e.Harness, string, error) {
	testCtx := e2e.GetWorkerHarness().GetTestContext()
	secondary, err := e2e.NewTestHarnessWithVMPool(testCtx, workerID)
	if err != nil {
		return nil, "", fmt.Errorf("create the secondary harness for worker %d: %w", workerID, err)
	}
	DeferCleanup(func() error {
		// Release the VM on both the success and error paths; the resource
		// cleanup error still propagates to Ginkgo.
		defer e2e.Cleanup(secondary)
		secondary.PrintAgentLogsIfFailed()
		secondary.CaptureDeploymentLogsIfFailed()
		if err := secondary.CleanUpAllTestResources(); err != nil {
			return fmt.Errorf("clean up the secondary device resources: %w", err)
		}
		return nil
	})
	secondary.SetTestContext(testCtx)
	if err := secondary.SetupVMFromPoolAndStartAgent(workerID); err != nil {
		return nil, "", fmt.Errorf("start the secondary VM for worker %d: %w", workerID, err)
	}
	deviceID, _ := secondary.EnrollAndWaitForOnlineStatus()
	if deviceID == "" {
		return nil, "", fmt.Errorf("the secondary device for worker %d did not enroll", workerID)
	}
	if err := waitForRegistryConfig(ctx, secondary, deviceID); err != nil {
		return nil, "", err
	}
	GinkgoWriter.Printf("Secondary device %s enrolled from pool worker %d\n", deviceID, workerID)
	return secondary, deviceID, nil
}

// replaceRegistryRepository replaces a fixture credential without changing its scope.
func replaceRegistryRepository(h *e2e.Harness, name, scope, endpoint, username, password string, mode v1beta1.OciRepoSpecAccessMode, enabled bool) error {
	auth, err := dockerRegistryAuth(username, password)
	if err != nil {
		return err
	}
	return replaceOCIRegistryRepository(h, name, v1beta1.OciRepoSpec{
		Registry: endpoint, Namespace: &scope, OciAuth: auth, AccessMode: &mode, DevicePullAccess: &enabled,
	}, nil)
}

// replaceOCIRegistryRepository replaces an existing Repository and keeps the cleanup
// label so the resource is still reaped with the test's other resources.
func replaceOCIRegistryRepository(h *e2e.Harness, name string, spec v1beta1.OciRepoSpec, extraLabels map[string]string) error {
	spec.Type = v1beta1.OciRepoSpecTypeOci
	var repositorySpec v1beta1.RepositorySpec
	if err := repositorySpec.FromOciRepoSpec(spec); err != nil {
		return err
	}
	labels := map[string]string{recoveryTestIDLabel: h.GetTestIDFromContext()}
	for key, value := range extraLabels {
		labels[key] = value
	}
	return h.ReplaceRepository(repositorySpec, v1beta1.ObjectMeta{Name: &name, Labels: &labels})
}

// caOnlyRepoSpec builds an endpoint-wide Repository that contributes trust without credentials.
func caOnlyRepoSpec(endpoint string, ca []byte) v1beta1.OciRepoSpec {
	return v1beta1.OciRepoSpec{
		Registry:               endpoint,
		AccessMode:             lo.ToPtr(v1beta1.Read),
		Scheme:                 lo.ToPtr(v1beta1.Https),
		SkipServerVerification: lo.ToPtr(false),
		CaCrt:                  lo.ToPtr(base64.StdEncoding.EncodeToString(ca)),
		DevicePullAccess:       lo.ToPtr(true),
	}
}

// waitForPull polls the registry log until the fixture's manifest and layer are
// downloaded by the given principal in the observation window. Agent-reported
// application status can still show the pre-eviction state, so the registry log
// is the authoritative signal that a fresh pull happened.
func waitForPull(ctx context.Context, endpoint auxiliary.RegistryEndpoint, image registryImage, since time.Time, username string) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(pollCtx context.Context) (bool, error) {
		lastErr = image.checkPull(pollCtx, endpoint, since, username, registryHTTPS)
		return lastErr == nil, nil
	})
	if err != nil {
		return fmt.Errorf("wait for pull of %s as %s: %w: %w", image.reference(), username, err, lastErr)
	}
	return nil
}

// removeGuestImage force-removes a cached image so the agent's next reconciliation must pull it again.
func removeGuestImage(ctx context.Context, h *e2e.Harness, ref string) error {
	if _, err := h.VM.RunSSHContext(ctx, []string{"sudo", "podman", "image", "rm", "--force", ref}, nil); err != nil {
		return fmt.Errorf("remove guest image %s: %w", ref, err)
	}
	return nil
}

// assertRenderedVersionStays polls the device for the whole window and fails as
// soon as the applied rendered version leaves the baseline. Reads and sleeps are
// capped by the remaining window so the observation cannot overrun it, and a
// read that expires with the window ends the observation cleanly while a
// stalled read or parent cancellation fails with its own error.
func assertRenderedVersionStays(ctx context.Context, h *e2e.Harness, deviceID string, baseline int, window time.Duration) error {
	deadline := time.Now().Add(window)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		readTimeout := min(windowReadTimeout, remaining)
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		device, err := h.GetDeviceWithContext(readCtx, deviceID)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && readTimeout < windowReadTimeout && ctx.Err() == nil {
				return nil // the observation window expired mid-read
			}
			return fmt.Errorf("read device %s: %w", deviceID, err)
		}
		applied, err := e2e.GetRenderedVersion(device)
		if err != nil {
			return err
		}
		if applied != baseline {
			return fmt.Errorf("device %s rendered version is %d, want it to remain at %d", deviceID, applied, baseline)
		}
		sleep := min(util.POLLING, time.Until(deadline))
		if sleep <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleep):
		}
	}
}

// registryRenderAdvanced verifies the applied rendered version advances past the
// baseline while the device settles UpToDate.
func registryRenderAdvanced(baseline int) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		if device.Status == nil {
			return fmt.Errorf("device status has not been reported")
		}
		applied, err := e2e.GetRenderedVersion(device)
		if err != nil {
			return err
		}
		if applied <= baseline {
			return fmt.Errorf("applied version %d has not advanced past %d", applied, baseline)
		}
		if device.Status.Updated.Status != v1beta1.DeviceUpdatedStatusUpToDate {
			return fmt.Errorf("device update state is %s, want UpToDate", device.Status.Updated.Status)
		}
		return nil
	}
}

// registryPrefetchFailure verifies that a rendered update failed at the prefetch
// stage while the applied version is retained.
func registryPrefetchFailure(baseline int) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		if device.Status == nil {
			return fmt.Errorf("device status has not been reported")
		}
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		if condition == nil || condition.Status != v1beta1.ConditionStatusFalse || condition.Reason != string(v1beta1.UpdateStateError) ||
			!strings.Contains(condition.Message, registryPrefetchFail) {
			return fmt.Errorf("device has not reported a registry prefetch failure: %+v", condition)
		}
		applied, err := e2e.GetRenderedVersion(device)
		if err != nil {
			return err
		}
		if applied != baseline {
			return fmt.Errorf("applied version %d changed from the retained %d after the failed update", applied, baseline)
		}
		return nil
	}
}

// noSuccessfulPulls asserts that no manifest or layer download succeeded in the observation window.
func noSuccessfulPulls(ctx context.Context, endpoint auxiliary.RegistryEndpoint, repository string, since time.Time) error {
	requests, err := endpoint.Requests(ctx, repository, since)
	if err != nil {
		return err
	}
	for _, request := range requests {
		if request.Method == http.MethodGet && successfulRegistryRequest(request) {
			return fmt.Errorf("unexpected successful download for %s: %+v", repository, request)
		}
	}
	return nil
}

// noSuccessfulPullsAs asserts that no manifest or layer download succeeded for the given principal in the observation window.
func noSuccessfulPullsAs(ctx context.Context, endpoint auxiliary.RegistryEndpoint, repository string, since time.Time, username string) error {
	requests, err := endpoint.Requests(ctx, repository, since)
	if err != nil {
		return err
	}
	for _, request := range requests {
		if request.Method == http.MethodGet && successfulRegistryRequest(request) && request.Username == username {
			return fmt.Errorf("unexpected successful download as %q for %s: %+v", username, repository, request)
		}
	}
	return nil
}

// waitForRejectedPull polls the registry log until the fixture manifest is rejected for the given principal.
func waitForRejectedPull(ctx context.Context, endpoint auxiliary.RegistryEndpoint, image registryImage, since time.Time, username string) error {
	return wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(pollCtx context.Context) (bool, error) {
		requests, err := endpoint.Requests(pollCtx, image.repository, since)
		if err != nil {
			return false, err
		}
		for _, request := range requests {
			if request.Method == http.MethodGet && request.Path == image.manifestPath() &&
				request.Username == username && request.Status == http.StatusUnauthorized {
				return true, nil
			}
		}
		return false, nil
	})
}
