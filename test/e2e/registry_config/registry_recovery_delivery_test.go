package registry_config_test

import (
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	creationAppName       = "creation-app"
	fleetAppName          = "fleet-app"
	toggleAppName         = "toggle-app"
	recoveryFleetLabelKey = "fleet"
)

var _ = Describe("Repository change recovery", Label(registryLabel, "agent"), func() {
	Context("Creation recovery", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		// Pending: the agent marks a failed update's authored spec hash as permanently
		// failed (internal/agent/device/spec/queue.go) and then drops the Repository-only
		// recovery render that shares that hash, so the device never receives the new
		// credentials. Unblocks once the [DEV] stack clears the failed-hash entry when a
		// re-render changes the delivered registry configuration.
		It("When an enabled matching Repository is created it should recover standalone and fleet devices without workload edits", Label("slow"), Pending, func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			createScope := scope + "/create"

			By("Enrolling a second device and publishing workloads for both devices")
			second, deviceB, err := enrollSecondaryRegistryDevice(ctx, secondaryWorkerID(1))
			Expect(err).NotTo(HaveOccurred())
			endpoint := registry.Authenticated
			standaloneImage, err := publishRegistryWorkload(ctx, createScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			fleetImage, err := publishRegistryWorkload(ctx, createScope+"/fleet")
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PodmanImageExistsOnVM(rootUser, standaloneImage.reference())).To(BeFalse())
			Expect(second.PodmanImageExistsOnVM(rootUser, fleetImage.reference())).To(BeFalse())
			Expect(standaloneImage.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(fleetImage.checkFixtureCredentials(second, endpoint)).To(Succeed())

			By("Selecting the second device with a private fleet workload")
			fleetApp, err := e2e.NewContainerApplicationSpec(fleetAppName, fleetImage.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			fleetName := "recover-" + testID
			selector := v1beta1.LabelSelector{MatchLabels: &map[string]string{recoveryFleetLabelKey: fleetName}}
			Expect(harness.CreateOrUpdateTestFleet(fleetName, selector, v1beta1.DeviceSpec{
				Applications: &[]v1beta1.ApplicationProviderSpec{fleetApp},
			})).To(Succeed())
			baselineB, err := second.GetCurrentDeviceRenderedVersion(deviceB)
			Expect(err).NotTo(HaveOccurred())
			// Label without waiting for the rollout: the fleet workload's private pull is
			// expected to fail until the Repository exists, which LabelDeviceIntoFleet
			// would treat as a terminal update failure.
			Expect(second.SetLabelsForDevice(deviceB, map[string]string{recoveryFleetLabelKey: fleetName})).To(Succeed())

			By("Observing both private pulls fail without a matching Repository")
			standaloneApp, err := e2e.NewContainerApplicationSpec(creationAppName, standaloneImage.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			baselineA, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			failing := time.Now()
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(standaloneApp), registryPrefetchFail)).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, second, deviceB, "the fleet device to fail its private pull", registryPrefetchFailure(baselineB))).To(Succeed())
			Expect(noSuccessfulPulls(ctx, endpoint.RegistryEndpoint, standaloneImage.repository, failing)).To(Succeed())
			Expect(noSuccessfulPulls(ctx, endpoint.RegistryEndpoint, fleetImage.repository, failing)).To(Succeed())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			authoredA, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			fleetDevice, err := second.GetDevice(deviceB)
			Expect(err).NotTo(HaveOccurred())
			authoredB, err := authoredDeviceSpecJSON(fleetDevice)
			Expect(err).NotTo(HaveOccurred())

			By("Creating an enabled matching Repository")
			created := time.Now()
			Expect(createRegistryRepository(harness, "created-"+testID, createScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())

			By("Verifying both devices recover without workload edits")
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the created Repository to recover the standalone device", registryRenderAdvanced(baselineA))).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, second, deviceB, "the created Repository to recover the fleet device", registryRenderAdvanced(baselineB))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, creationAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(second.WaitForApplicationStatus(deviceB, fleetAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(standaloneImage.checkPull(ctx, endpoint.RegistryEndpoint, created, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(fleetImage.checkPull(ctx, endpoint.RegistryEndpoint, created, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed())
			Expect(second.PathExistsOnDevice(authFile)).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authoredA), "the authored workload must not change")
			fleetDevice, err = second.GetDevice(deviceB)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err = authoredDeviceSpecJSON(fleetDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authoredB), "the authored fleet workload must not change")
		})
	})

	Context("Delivery toggling", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When a Repository is disabled and re-enabled it should withdraw and restore delivery without workload edits", func(ctx SpecContext) {
			testID := harness.GetTestIDFromContext()
			toggleScope := scope + "/toggle"
			repoName := "toggle-" + testID

			By("Deploying a private workload through an enabled Repository")
			endpoint := registry.Authenticated
			image, err := publishRegistryWorkload(ctx, toggleScope+"/app")
			Expect(err).NotTo(HaveOccurred())
			Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
			Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
			Expect(createRegistryRepository(harness, repoName, toggleScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
			app, err := e2e.NewContainerApplicationSpec(toggleAppName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			deployed := time.Now()
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(app))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, toggleAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, deployed, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed())
			applied, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			authored, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())

			By("Disabling device delivery by replacing only the delivery flag")
			Expect(replaceRegistryRepository(harness, repoName, toggleScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, false)).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "delivery withdrawal to render", registryRenderAdvanced(applied))).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err := authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authored), "the authored workload must not change")
			withdrawn, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())

			By("Forcing a fresh pull to prove the credential is withdrawn")
			Expect(removeGuestImage(harness, image.reference())).To(Succeed())
			withdrawnAt := time.Now()
			Expect(waitForRejectedPull(ctx, endpoint.RegistryEndpoint, image, withdrawnAt, "")).To(Succeed())
			Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())

			By("Re-enabling delivery and verifying restoration")
			reenabled := time.Now()
			Expect(replaceRegistryRepository(harness, repoName, toggleScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
			Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "delivery restoration to render", registryRenderAdvanced(withdrawn))).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, toggleAppName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed())
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, reenabled, endpoint.Username, registryHTTPS)).To(Succeed())
			device, err = harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			specJSON, err = authoredDeviceSpecJSON(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(specJSON).To(Equal(authored), "the authored workload must not change")
		})
	})
})
