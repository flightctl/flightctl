package registry_config_test

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	deletionAppName  = "deletion-app"
	retentionAppName = "retention-app"
	sharedOneAppName = "shared-one"
	sharedTwoAppName = "shared-two"
	soloAppName      = "solo-app"

	invalidGitRepositoryName = "not-existing-repo"
	invalidGitConfigName     = "registry-recovery-invalid-config"
	invalidGitConfigPath     = "/configuration/config.yaml"
)

var _ = Describe("Repository change recovery", Label(registryLabel, "agent"), func() {
	Context("Deletion and reselection", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When selected Repositories are deleted it should reselect an eligible fallback or remove generated settings", Label("slow"), func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			delScope := scope + "/del"

			By("Enrolling a second device and publishing workloads at two scopes")
			second, deviceB, err := enrollSecondaryRegistryDevice(ctx, secondaryWorkerID(1))
			Expect(err).NotTo(HaveOccurred())
			endpoint := registry.Authenticated
			exactRepo := delScope + "/app"
			otherRepo := delScope + "/other"
			imageA, err := publishRegistryWorkload(ctx, exactRepo)
			Expect(err).NotTo(HaveOccurred())
			imageB, err := publishRegistryWorkload(ctx, otherRepo)
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PodmanImageExistsOnVM(rootUser, imageA.reference())).To(BeFalse())
			Expect(second.PodmanImageExistsOnVM(rootUser, imageB.reference())).To(BeFalse())
			Expect(imageA.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(imageB.checkFixtureCredentials(second, endpoint)).To(Succeed())

			By("Selecting an exact-path supplier and a broader fallback with different credentials")
			authA, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
			Expect(err).NotTo(HaveOccurred())
			Expect(createOCIRegistryRepository(harness, "narrow-"+testID, v1beta1.OciRepoSpec{
				Registry: endpoint.HostPort, Repository: &exactRepo, OciAuth: authA,
				AccessMode: lo.ToPtr(v1beta1.Read), DevicePullAccess: lo.ToPtr(true),
			})).To(Succeed())
			Expect(createRegistryRepository(harness, "broad-"+testID, delScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())

			By("Deploying both workloads and capturing the rendered-version baselines")
			appA, err := e2e.NewContainerApplicationSpec(deletionAppName, imageA.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appB, err := e2e.NewContainerApplicationSpec(deletionAppName, imageB.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			deployed := time.Now()
			Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{appA})).To(Succeed())
			Expect(second.SetDeviceApplications(deviceB, &[]v1beta1.ApplicationProviderSpec{appB})).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, deletionAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(second.WaitForApplicationStatus(deviceB, deletionAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(imageA.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(imageB.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.AlternateUsername, registryHTTPS)).To(Succeed())
			baselineA, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			baselineB, err := second.GetCurrentDeviceRenderedVersion(deviceB)
			Expect(err).NotTo(HaveOccurred())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			authoredA, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())

			By("Deleting the exact-path supplier and verifying fallback reselection")
			firstDeletion := time.Now()
			Expect(harness.DeleteRepository("narrow-" + testID)).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the fallback credential to render", registryRenderAdvanced(baselineA))).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authoredA), "the authored workload must not change")
			reselected, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(removeGuestImage(ctx, harness, imageA.reference())).To(Succeed())
			Expect(waitForPull(ctx, endpoint.RegistryEndpoint, imageA, firstDeletion, endpoint.AlternateUsername)).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, deletionAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(noSuccessfulPullsAs(ctx, endpoint.RegistryEndpoint, exactRepo, firstDeletion, endpoint.Username)).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, second, deviceB, baselineB, fanoutQuietWindow)).To(Succeed())

			By("Deleting the fallback supplier and verifying settings removal")
			secondDeletion := time.Now()
			Expect(harness.DeleteRepository("broad-" + testID)).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "settings removal to render", registryRenderAdvanced(reselected))).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, second, deviceB, "settings removal to render on the second device", registryRenderAdvanced(baselineB))).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			Expect(second.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			Expect(harness.RunningPodmanContainerIDsOnVM(rootUser, imageA.reference())).NotTo(BeEmpty(), "the cached workload must keep running")
			Expect(second.RunningPodmanContainerIDsOnVM(rootUser, imageB.reference())).NotTo(BeEmpty(), "the cached workload must keep running")

			By("Requiring a forced fresh pull to be rejected without credentials")
			Expect(removeGuestImage(ctx, harness, imageA.reference())).To(Succeed())
			Expect(waitForRejectedPull(ctx, endpoint.RegistryEndpoint, imageA, secondDeletion, "")).To(Succeed())
			Expect(harness.PodmanImageExistsOnVM(rootUser, imageA.reference())).To(BeFalse())
		})
	})

	Context("Failure retention", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When an unrelated render error blocks deletion reconciliation it should retain the last rendered state until fixed", func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			retainScope := scope + "/retain"

			By("Deploying a private workload through an automatically selected Repository")
			endpoint := registry.Authenticated
			image, err := publishRegistryWorkload(ctx, retainScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
			Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, "retain-"+testID, retainScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
			app, err := e2e.NewContainerApplicationSpec(retentionAppName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			deployed := time.Now()
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(app))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, retentionAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.Username, registryHTTPS)).To(Succeed())
			baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed())

			By("Blocking renders with an unrelated invalid config")
			var invalidConfig v1beta1.ConfigProviderSpec
			Expect(invalidConfig.FromGitConfigProviderSpec(invalidGitConfigSpec())).To(Succeed())
			Expect(harness.UpdateDeviceWithRetries(deviceID, setDeviceConfigs(invalidConfig))).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the invalid config to block rendering", renderBlockedByInvalidConfig(baseline))).To(Succeed())

			By("Deleting the selected supplier while rendering is blocked")
			// Observe the deletion-triggered fan-out before asserting retention: the
			// error, applied version and auth file are already in their expected state,
			// so only a new Repository dependency-change event ties the checks to the
			// deletion rather than to unrelated dependency changes.
			before, err := countRepositoryChangeEvents(ctx, harness, deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.DeleteRepository("retain-" + testID)).To(Succeed())
			Expect(waitForRepositoryChangeRender(ctx, harness, deviceID, before)).To(Succeed())
			Expect(assertRenderedVersionStays(ctx, harness, deviceID, baseline, fanoutQuietWindow)).To(Succeed())
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed(), "the last successful credentials must be retained")
			Expect(harness.RunningPodmanContainerIDsOnVM(rootUser, image.reference())).NotTo(BeEmpty(), "the retained workload must keep running")

			By("Fixing the config error and verifying settings removal")
			fixed := time.Now()
			Expect(harness.UpdateDeviceWithRetries(deviceID, setDeviceConfigs())).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the repaired config to render", registryRenderAdvanced(baseline))).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			Expect(harness.RunningPodmanContainerIDsOnVM(rootUser, image.reference())).NotTo(BeEmpty(), "the cached workload must keep running")
			Expect(noSuccessfulPulls(ctx, endpoint.RegistryEndpoint, image.repository, fixed)).To(Succeed())
		})
	})

	Context("Shared credential retention", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When consumers share a credential it should keep the shared entry until the last consumer is removed", func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			sharedScope := scope + "/shared"
			soloScope := scope + "/solo"
			endpoint := registry.Authenticated

			By("Publishing three workloads and selecting a shared plus a distinct credential")
			imageOne, err := publishRegistryWorkload(ctx, sharedScope+"/one")
			Expect(err).NotTo(HaveOccurred())
			imageTwo, err := publishRegistryWorkload(ctx, sharedScope+"/two")
			Expect(err).NotTo(HaveOccurred())
			imageSolo, err := publishRegistryWorkload(ctx, soloScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			for _, image := range []registryImage{imageOne, imageTwo, imageSolo} {
				Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
			}
			Expect(imageOne.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(imageSolo.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, "shared-"+testID, sharedScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
			Expect(createRegistryRepository(harness, "solo-"+testID, soloScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())

			By("Running all three consumers with both credentials delivered")
			appOne, err := e2e.NewContainerApplicationSpec(sharedOneAppName, imageOne.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appTwo, err := e2e.NewContainerApplicationSpec(sharedTwoAppName, imageTwo.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			appSolo, err := e2e.NewContainerApplicationSpec(soloAppName, imageSolo.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			deployed := time.Now()
			Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{appOne, appTwo, appSolo})).To(Succeed())
			for _, name := range []string{sharedOneAppName, sharedTwoAppName, soloAppName} {
				Expect(harness.WaitForApplicationStatus(deviceID, name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			}
			Expect(imageOne.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(imageSolo.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.AlternateUsername, registryHTTPS)).To(Succeed())
			sharedEntry := endpoint.HostPort + "/" + sharedScope
			soloEntry := endpoint.HostPort + "/" + soloScope
			for _, entry := range []string{sharedEntry, soloEntry} {
				present, err := authFileContainsScope(ctx, harness, entry)
				Expect(err).NotTo(HaveOccurred())
				Expect(present).To(BeTrue(), "the generated auth file must contain %s", entry)
			}

			By("Removing one shared-scope consumer")
			removal := time.Now()
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(appTwo, appSolo))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, sharedTwoAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, soloAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(deviceApplicationNames(device)).To(ConsistOf(sharedTwoAppName, soloAppName))
			present, err := authFileContainsScope(ctx, harness, sharedEntry)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeTrue(), "the shared entry must remain while a consumer still needs it")
			present, err = authFileContainsScope(ctx, harness, soloEntry)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeTrue())

			By("Removing the last shared-scope consumer")
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(appSolo))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, soloAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			Expect(deviceApplicationNames(device)).To(ConsistOf(soloAppName))
			present, err = authFileContainsScope(ctx, harness, sharedEntry)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeFalse(), "the shared entry must be removed with its last consumer")
			present, err = authFileContainsScope(ctx, harness, soloEntry)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeTrue(), "the independent credential must remain usable")
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed())
			Expect(noSuccessfulPulls(ctx, endpoint.RegistryEndpoint, imageOne.repository, removal)).To(Succeed())
		})
	})
})

// renderBlockedByInvalidConfig verifies that a render-blocking config error
// retains the last successful applied version.
func renderBlockedByInvalidConfig(baseline int) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		if device.Status == nil {
			return fmt.Errorf("device status has not been reported")
		}
		if !e2e.ConditionStatusExists(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid, v1beta1.ConditionStatusFalse) {
			return fmt.Errorf("device has not reported an invalid desired spec")
		}
		applied, err := e2e.GetRenderedVersion(device)
		if err != nil {
			return err
		}
		if applied != baseline {
			return fmt.Errorf("applied version %d changed from the retained %d while rendering was blocked", applied, baseline)
		}
		return nil
	}
}

// setDeviceConfigs replaces the device's config provider list.
func setDeviceConfigs(configs ...v1beta1.ConfigProviderSpec) func(*v1beta1.Device) {
	if configs == nil {
		configs = []v1beta1.ConfigProviderSpec{}
	}
	return func(device *v1beta1.Device) {
		device.Spec.Config = &configs
	}
}

// invalidGitConfigSpec references a git repository that does not exist so renders fail validation.
func invalidGitConfigSpec() v1beta1.GitConfigProviderSpec {
	return v1beta1.GitConfigProviderSpec{
		GitRef: struct {
			Path           string `json:"path"`
			Repository     string `json:"repository"`
			TargetRevision string `json:"targetRevision"`
		}{Path: invalidGitConfigPath, Repository: invalidGitRepositoryName, TargetRevision: "main"},
		Name: invalidGitConfigName,
	}
}

// authFileContainsScope reports whether the generated auth file has an entry for the registry scope.
func authFileContainsScope(ctx SpecContext, h *e2e.Harness, scope string) (bool, error) {
	_, err := h.VM.RunSSHContext(ctx, []string{"sudo", "grep", "-Fq", "--", `'"` + scope + `"'`, authFile}, nil)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("inspect %s for scope %s: %w", authFile, scope, err)
}

// deviceApplicationNames returns the names of the applications reported in device status.
func deviceApplicationNames(device *v1beta1.Device) []string {
	if device.Status == nil {
		return nil
	}
	names := make([]string, 0, len(device.Status.Applications))
	for _, app := range device.Status.Applications {
		names = append(names, app.Name)
	}
	return names
}

// countRepositoryChangeEvents returns how many dependency-change events the
// device has recorded for Repository changes.
func countRepositoryChangeEvents(ctx context.Context, h *e2e.Harness, deviceID string) (int, error) {
	events, err := h.GetDeviceEventsWithContext(ctx, deviceID, lo.ToPtr(v1beta1.EventReasonDependencyChangeDetected))
	if err != nil {
		return 0, err
	}
	count := 0
	for _, event := range events {
		if event.Details == nil {
			return 0, fmt.Errorf("dependency-change event %s has no details", lo.FromPtr(event.Metadata.Name))
		}
		details, err := event.Details.AsDependencyChangeDetectedDetails()
		if err != nil {
			return 0, fmt.Errorf("decode dependency-change details of event %s: %w", lo.FromPtr(event.Metadata.Name), err)
		}
		if details.ResourceKey == domain.OCIRepositoryChangeResourceKey {
			count++
		}
	}
	return count, nil
}

// waitForRepositoryChangeRender polls until the device records another
// Repository dependency-change event, tying retention checks to the
// deletion-triggered fan-out.
func waitForRepositoryChangeRender(ctx context.Context, h *e2e.Harness, deviceID string, before int) error {
	return wait.PollUntilContextTimeout(ctx, util.POLLING, util.TIMEOUT, true, func(pollCtx context.Context) (bool, error) {
		count, err := countRepositoryChangeEvents(pollCtx, h, deviceID)
		if err != nil {
			return false, err
		}
		return count > before, nil
	})
}
