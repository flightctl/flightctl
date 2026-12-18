//go:build linux

package packagemodemigration_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	periodic "github.com/flightctl/flightctl/internal/periodic_checker"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

const (
	opsFleetPrefix = "mixed-fleet-ops"
	opsLabelKey    = "mixed-fleet-ops-suite"
	opsConfigName  = "mixed-fleet-ops-inline"
	opsConfigPath  = "/etc/flightctl/mixed-fleet-ops.conf"

	opsMissingUserPrefix = "no-such-user-" // agent-only failure: valid owner format, absent on the device

	opsAppName = "mixed-fleet-ops-app"

	opsConfigBefore  = "mixed-fleet-ops=before"
	opsConfigAfter   = "mixed-fleet-ops=after"
	opsUpdateTimeout = "120s"
	// opsHeldUpdateTimeout outlasts the whole agent pause in the held-rollout
	// spec, so the paused member is never counted as timed out.
	opsHeldUpdateTimeout = "30m"
	opsSuccessThreshold  = v1beta1.Percentage("100%")

	opsPollInterval    = 5 * time.Second
	opsEnrollTimeout   = 5 * time.Minute
	opsPeriodicTimeout = 3 * time.Minute

	rsFleetPrefix      = "rs-migration-test"
	rsLabelKey         = "rs-migration-test-suite"
	rsGitRepoName      = "rs-migration-fleet"
	rsSyncName         = "rs-migration-sync"
	rsConfigContent    = "rs-test=ok"
	controlFleetPrefix = "control-migration-test"
	controlLabelKey    = "control-migration-test-suite"

	rollbackFleetPrefix = "rollback-test"
	rollbackLabelKey    = "rollback-test-suite"
)

// ---------------------------------------------------------------------------
// 1. Mixed-fleet steady-state operations
// ---------------------------------------------------------------------------

var _ = Describe("Mixed-fleet steady-state operations", Ordered, Label("package-mode", "migration", "slow"), func() {
	var (
		harness      *e2e.Harness
		imageHarness *e2e.Harness
		providers    *infra.Providers
		packageAgent *e2e.PackageModeAgent

		fleetName     string
		selector      v1beta1.LabelSelector
		guardedImage  string
		rawImage      string
		packageDevice string
		imageDevice   string
	)

	BeforeAll(func() {
		harness = e2e.GetWorkerHarness()
		providers = setup.GetDefaultProviders()
		Expect(providers).ToNot(BeNil())

		// Refuse to mutate unless the whole deployment is empty and exclusively
		// ours, even when a filtered run selects only this block.
		requireExclusiveDeployment(harness, providers)

		ctx := harness.GetTestContext()

		// Build the fleet with a guarded OS image (simulates post-migration state).
		fleetName = uniqueOpsName(opsFleetPrefix)
		selector = v1beta1.LabelSelector{
			MatchLabels: &map[string]string{opsLabelKey: fleetName},
		}
		rawImage = harness.GetDeviceImageRefForFleet(
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
			testutil.DeviceTags.V2,
		)
		guardedImage = fmt.Sprintf(osImageGuardFormat, rawImage)

		inlineConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: opsConfigBefore,
		}})
		Expect(err).ToNot(HaveOccurred())

		// Use a FleetSpec with a rollout policy so the controller tracks
		// the RolloutInProgress condition. A single 100%-limit batch means
		// all devices are selected at once and the rollout completes only
		// when every device converges.
		devSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{inlineConfig},
		}
		fleetSpec := opsFleetSpec(selector, devSpec)
		Expect(harness.CreateOrUpdateTestFleet(fleetName, fleetSpec)).To(Succeed())
		DeferCleanup(func() {
			Expect(harness.DeleteFleetIgnoreNotFound(fleetName)).To(Succeed())
		})

		// Enroll the image-mode device into the fleet.
		workerID := GinkgoParallelProcess()*100 + 10
		imageHarness, err = e2e.NewTestHarnessWithVMPool(ctx, workerID)
		Expect(err).ToNot(HaveOccurred())
		imageHarness.SetTestContext(ctx)
		DeferCleanup(func() {
			imageHarness.PrintAgentLogsIfFailed()
			imageHarness.CaptureDeploymentLogsIfFailed()
			Expect(imageHarness.CleanUpAllTestResources()).To(Succeed())
		})
		Expect(imageHarness.SetupVMFromPoolAndStartAgent(workerID)).To(Succeed())
		imageDevice, _ = imageHarness.EnrollAndWaitForOnlineStatus(
			map[string]string{opsLabelKey: fleetName})
		DeferCleanup(func() { deleteDeviceIfNamed(harness, imageDevice) })
		Expect(imageDevice).ToNot(BeEmpty())

		// Enroll the package-mode device as STANDALONE (no fleet labels yet).
		startCtx, startCancel := context.WithTimeout(ctx, opsEnrollTimeout)
		defer startCancel()
		packageAgent, err = e2e.StartPackageModeAgent(
			startCtx,
			e2e.GetAgentConfigDir(),
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
		)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCancel()
			if err := packageAgent.Stop(stopCtx); err != nil {
				GinkgoWriter.Printf("Stop(ops package-mode agent): %v\n", err)
			}
		})
		packageDevice, err = e2e.EnrollPackageModeAgent(
			ctx, harness, packageAgent, nil, opsEnrollTimeout, opsPollInterval)
		DeferCleanup(func() { deleteDeviceIfNamed(harness, packageDevice) })
		Expect(err).ToNot(HaveOccurred())

		// Image-mode device must join the fleet and become UpToDate.
		Eventually(func(g Gomega) {
			device, err := harness.GetDevice(imageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(device.Metadata.Owner).ToNot(BeNil())
			g.Expect(*device.Metadata.Owner).To(Equal("Fleet/" + fleetName))
			g.Expect(device.Status).ToNot(BeNil())
			g.Expect(device.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpMigrationDiagnostics(harness, packageAgent, fleetName, packageDevice, imageDevice)
		}
	})

	// ----- Spec 2: OS target write rejection ---------------------------------
	// The API server blocks OS-target writes to package-mode devices at
	// admission: standalone gets ErrOsTargetNotSupportedOnPackageMode, fleet-
	// bound gets ErrUpdatingResourceWithOwnerNotAllowed. These are server-side
	// guards that prevent an incompatible spec from being persisted. The agent
	// never sees the write.
	//
	// Agent-side OutOfDate from an incompatible OS target that actually reaches
	// the device via the fleet template is covered by the existing
	// package_mode suite ("keeps the package-mode device OutOfDate when the
	// fleet adds spec.os.image") and also by spec 3 below (rollout blocking).

	It("rejects OS target writes to standalone and fleet-bound package-mode devices", func() {
		By("verifying the standalone package-mode device has no fleet owner")
		device, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(lo.FromPtr(device.Metadata.Owner)).To(BeEmpty(),
			"the package-mode device must be standalone before the first fleet-bound test")

		By("attempting a direct OS image write to the standalone device")
		beforeVersion := renderedVersionOf(device)
		beforeSummary := device.Status.Summary.Status
		err = harness.UpdateDevice(packageDevice, func(d *v1beta1.Device) {
			d.Spec.Os = &v1beta1.DeviceOsSpec{Image: "quay.io/example/incompatible:v1"}
		})
		Expect(err).To(HaveOccurred(), "API must reject OS target writes to package-mode devices")
		Expect(err.Error()).To(SatisfyAny(
			ContainSubstring("not supported on package-mode"),
			ContainSubstring("os target"),
		))

		By("verifying the standalone device is unchanged after rejection")
		after, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(renderedVersionOf(after)).To(Equal(beforeVersion),
			"rendered version must not change after a rejected write")
		Expect(after.Status.Summary.Status).To(Equal(beforeSummary),
			"device summary must be unchanged after a rejected write")
		if after.Spec != nil && after.Spec.Os != nil {
			Expect(after.Spec.Os.Image).To(BeEmpty(),
				"a standalone package-mode device must still have no OS target")
		}

		By("labeling the package-mode device into the fleet")
		Expect(harness.SetLabelsForDevice(packageDevice,
			map[string]string{opsLabelKey: fleetName})).To(Succeed())
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(lo.FromPtr(d.Metadata.Owner)).To(Equal("Fleet/" + fleetName))
		}, opsEnrollTimeout, opsPollInterval).Should(Succeed())

		// Wait for the package-mode device to reach UpToDate in the guarded fleet.
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("attempting a direct OS image write to the fleet-bound device")
		fleetBound, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		fleetBoundVersion := renderedVersionOf(fleetBound)

		err = harness.UpdateDevice(packageDevice, func(d *v1beta1.Device) {
			d.Spec.Os = &v1beta1.DeviceOsSpec{Image: "quay.io/example/incompatible:v2"}
		})
		Expect(err).To(HaveOccurred(), "API must reject spec writes to fleet-bound devices")
		Expect(err.Error()).To(SatisfyAny(
			ContainSubstring("has an owner"),
			ContainSubstring("not allowed"),
		))

		By("verifying the fleet-bound device is unchanged and still owned")
		afterFleet, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(renderedVersionOf(afterFleet)).To(Equal(fleetBoundVersion),
			"rendered version must not change after a rejected write")
		Expect(lo.FromPtr(afterFleet.Metadata.Owner)).To(Equal("Fleet/"+fleetName),
			"the device must remain owned by the fleet after a rejected write")
		Expect(afterFleet.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate),
			"UpToDate status must be preserved after a rejected write")
	})

	// ----- Spec 1a: Configuration failure and recovery -----------------------
	// Uses an inline config whose file owner does not exist on the device. The
	// server validates only the owner's format, so it renders and dispatches the
	// spec; the agent discovers the failure when it resolves the owner while
	// writing the file. A Git config with a bad revision cannot serve here: the
	// server clones the revision during render and never dispatches the spec.

	It("dispatches but does not apply a failing configuration and recovers on correction", func() {
		By("recording the package-mode device version before the failure")
		beforeVersion, err := harness.GetCurrentDeviceRenderedVersion(packageDevice)
		Expect(err).ToNot(HaveOccurred())

		By("pushing a fleet template with a file owned by a user that does not exist")
		missingUser := opsMissingUserPrefix + uuid.New().String()[:8]
		brokenConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: opsConfigBefore,
			User:    v1beta1.Username(missingUser),
		}})
		Expect(err).ToNot(HaveOccurred())

		brokenSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{brokenConfig},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, opsFleetSpec(selector, brokenSpec))).To(Succeed())

		By("waiting for the agent to report the failing update")
		waitForAgentUpdateError(harness, packageDevice, missingUser)

		By("verifying the failing desired version was dispatched but not applied")
		failingDevice, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		failingDesired, err := desiredRenderedVersion(failingDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(failingDesired).To(BeNumerically(">", beforeVersion),
			"a new desired version must be dispatched for the broken spec")
		Expect(renderedVersionOf(failingDevice)).To(Equal(beforeVersion),
			"the reported rendered version must NOT advance past the pre-failure version")

		By("verifying the OS target is still empty on the package-mode device")
		if failingDevice.Spec != nil && failingDevice.Spec.Os != nil {
			Expect(failingDevice.Spec.Os.Image).To(BeEmpty(),
				"the guard must still render an empty OS target for package-mode")
		}

		By("correcting the fixture by removing the broken owner")
		inlineConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: opsConfigBefore,
		}})
		Expect(err).ToNot(HaveOccurred())
		fixedSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{inlineConfig},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, opsFleetSpec(selector, fixedSpec))).To(Succeed())

		By("waiting for the package-mode device to recover to UpToDate")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", beforeVersion),
				"the rendered version must advance after recovery")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	// ----- Spec 1b: Application failure and recovery -------------------------

	It("dispatches but does not apply a failing application and recovers on correction", func() {
		By("recording the package-mode device version before the failure")
		beforeVersion, err := harness.GetCurrentDeviceRenderedVersion(packageDevice)
		Expect(err).ToNot(HaveOccurred())

		By("pushing a fleet template with a non-pullable application")
		// The image reference is well-formed (passes admission) but the tag
		// does not exist in the registry, so the agent fails at pull time.
		brokenAppImage := harness.GetSleepAppImageRefForFleet(
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
			"nonexistent-tag-"+uuid.New().String()[:8],
		)
		brokenApp, err := e2e.BuildImageAppSpec(opsAppName, v1beta1.AppTypeCompose, brokenAppImage)
		Expect(err).ToNot(HaveOccurred())

		inlineConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: opsConfigBefore,
		}})
		Expect(err).ToNot(HaveOccurred())

		brokenSpec := v1beta1.DeviceSpec{
			Os:           &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config:       &[]v1beta1.ConfigProviderSpec{inlineConfig},
			Applications: &[]v1beta1.ApplicationProviderSpec{brokenApp},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, opsFleetSpec(selector, brokenSpec))).To(Succeed())

		By("waiting for the agent to report the failing application update")
		waitForAgentUpdateError(harness, packageDevice, opsAppName)

		By("verifying the failing desired version was dispatched but not applied")
		failingDevice, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		failingDesired, err := desiredRenderedVersion(failingDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(failingDesired).To(BeNumerically(">", beforeVersion),
			"a new desired version must be dispatched for the broken app spec")
		Expect(renderedVersionOf(failingDevice)).To(Equal(beforeVersion),
			"the reported rendered version must NOT advance past the pre-failure version")

		By("correcting the fixture by removing the failing application")
		fixedSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{inlineConfig},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, opsFleetSpec(selector, fixedSpec))).To(Succeed())

		By("waiting for the package-mode device to recover to UpToDate")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", beforeVersion),
				"the rendered version must advance after recovery")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	// ----- Spec 3: Fleet rollout policy with incompatible OS target ----------
	// With a rollout policy (100% batch), an incompatible OS target that the
	// package-mode agent rejects must cause the rollout to suspend rather than
	// complete. The RolloutInProgress condition transitions to
	// Status=False/Reason=Suspended, NOT to Inactive (which would mean success).
	// When the guard is restored, a new rollout starts and completes to Inactive.

	It("suspends the rollout for an incompatible OS target and completes after the guard is restored", func() {
		By("recording versions before the rollout")
		pkgBefore, err := harness.GetCurrentDeviceRenderedVersion(packageDevice)
		Expect(err).ToNot(HaveOccurred())

		By("pushing a fleet template with a LITERAL (unguarded) OS image")
		inlineConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: opsConfigAfter,
		}})
		Expect(err).ToNot(HaveOccurred())

		literalSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: rawImage},
			Config: &[]v1beta1.ConfigProviderSpec{inlineConfig},
		}
		literalFleet := opsFleetSpec(selector, literalSpec)
		Expect(harness.CreateOrUpdateTestFleet(fleetName, literalFleet)).To(Succeed())

		By("confirming the package-mode device is OutOfDate from the incompatible OS target")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusOutOfDate))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("verifying the new desired version was dispatched but the applied version did not advance")
		pkgDevice, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		pkgDesired, err := desiredRenderedVersion(pkgDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(pkgDesired).To(BeNumerically(">", pkgBefore),
			"a new desired version must be dispatched for the incompatible spec")
		Expect(renderedVersionOf(pkgDevice)).To(Equal(pkgBefore),
			"the applied version must not advance past the pre-rollout version")

		By("waiting for the rollout to suspend (not complete) due to the incompatible device")
		harness.WaitForFleetUpdateToFail(fleetName)
		suspendedCond, err := harness.GetRolloutStatus(fleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(suspendedCond.Reason).To(Equal(v1beta1.RolloutSuspendedReason),
			"the rollout must be Suspended, not Inactive (completed)")
		Expect(suspendedCond.Status).To(Equal(v1beta1.ConditionStatusFalse))
		GinkgoWriter.Printf("rollout suspended: message=%q\n", suspendedCond.Message)

		By("restoring the guarded template to reconcile the package-mode device")
		guardedSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{inlineConfig},
		}
		guardedFleet := opsFleetSpec(selector, guardedSpec)
		Expect(harness.CreateOrUpdateTestFleet(fleetName, guardedFleet)).To(Succeed())

		By("waiting for the rollout to complete (Inactive) after the guard is restored")
		Eventually(func(g Gomega) {
			cond, err := harness.GetRolloutStatus(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(cond.Status).To(Equal(v1beta1.ConditionStatusFalse))
			g.Expect(cond.Reason).To(Equal(v1beta1.RolloutInactiveReason),
				"the rollout must reach Inactive (completed) after the guard is restored")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming both devices are UpToDate and the package-mode version advanced")
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(f.Status).ToNot(BeNil())
			g.Expect(f.Status.DevicesSummary).ToNot(BeNil())
			g.Expect(f.Status.DevicesSummary.Total).To(BeEquivalentTo(2))
			g.Expect(f.Status.DevicesSummary.UpdateStatus[string(v1beta1.DeviceUpdatedStatusUpToDate)]).
				To(BeEquivalentTo(2))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", pkgBefore))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	// ----- Spec 3b: Rollout held then completed for an applicable change -----
	// An applicable configuration change is pushed while the package-mode agent
	// is paused (systemctl stop). The rollout must NOT reach Inactive while the
	// agent is down. After the agent resumes, both devices converge and the
	// rollout reaches Inactive (completed). This uses version binding to avoid
	// matching stale conditions from prior specs.

	It("holds rollout while the package-mode agent is paused and completes after it resumes", func() {
		pkgBefore, err := harness.GetCurrentDeviceRenderedVersion(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		// Each device has its own rendered-version counter, and the
		// package-mode device accrued extra renders by enrolling standalone
		// before it joined the fleet. The image member has to be compared
		// against its own baseline, or the wait below can time out even
		// though it applied the change.
		imgBefore, err := harness.GetCurrentDeviceRenderedVersion(imageDevice)
		Expect(err).ToNot(HaveOccurred())

		By("pausing the package-mode agent (systemctl stop inside the container)")
		// Registered before the stop: if the stop takes effect but its response
		// is lost, the restart must still run. Starting a running unit is a no-op.
		DeferCleanup(func() {
			// Always restart the agent so later specs and cleanup work. The
			// result is reported rather than discarded: an agent that stays
			// down would make every later spec fail for an unrelated reason.
			resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer resumeCancel()
			exitCode, _, err := packageAgent.Container.Exec(resumeCtx,
				[]string{"systemctl", "start", "flightctl-agent"})
			Expect(err).ToNot(HaveOccurred(), "restarting the package-mode agent must succeed")
			Expect(exitCode).To(Equal(0), "systemctl start flightctl-agent must succeed")
		})
		pauseCtx, pauseCancel := context.WithTimeout(harness.GetTestContext(), 30*time.Second)
		defer pauseCancel()
		exitCode, _, execErr := packageAgent.Container.Exec(pauseCtx,
			[]string{"systemctl", "stop", "flightctl-agent"})
		Expect(execErr).ToNot(HaveOccurred())
		Expect(exitCode).To(Equal(0), "systemctl stop flightctl-agent must succeed")

		By("pushing an applicable configuration change")
		newConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: "mixed-fleet-ops=held-rollout-test",
		}})
		Expect(err).ToNot(HaveOccurred())

		heldSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: guardedImage},
			Config: &[]v1beta1.ConfigProviderSpec{newConfig},
		}
		// The update timeout outlasts the whole pause. With the default timeout
		// the paused member would be counted as timed out, the batch would store
		// a failed report, and the rollout would stay Suspended after the agent
		// resumes because nothing recomputes a completed batch's report.
		heldFleet := opsFleetSpecWithTimeout(selector, heldSpec, opsHeldUpdateTimeout)
		Expect(harness.CreateOrUpdateTestFleet(fleetName, heldFleet)).To(Succeed())

		By("waiting for the image-mode device to apply the change (it is online)")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(imageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", imgBefore))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming the rollout has not completed while the package-mode agent is down")
		// The rollout should be Active (waiting for all devices) or possibly
		// timed out to Suspended, but NOT Inactive (completed).
		cond, err := harness.GetRolloutStatus(fleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(cond.Reason).ToNot(Equal(v1beta1.RolloutInactiveReason),
			"the rollout must NOT be Inactive (completed) while the package-mode agent is paused")

		By("resuming the package-mode agent")
		resumeCtx, resumeCancel := context.WithTimeout(harness.GetTestContext(), 30*time.Second)
		defer resumeCancel()
		exitCode, _, execErr = packageAgent.Container.Exec(resumeCtx,
			[]string{"systemctl", "start", "flightctl-agent"})
		Expect(execErr).ToNot(HaveOccurred())
		Expect(exitCode).To(Equal(0), "systemctl start flightctl-agent must succeed")

		By("waiting for the rollout to complete (Inactive) after the agent resumes")
		Eventually(func(g Gomega) {
			cond, err := harness.GetRolloutStatus(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(cond.Status).To(Equal(v1beta1.ConditionStatusFalse))
			g.Expect(cond.Reason).To(Equal(v1beta1.RolloutInactiveReason),
				"the rollout must reach Inactive (completed) after the agent resumes")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming the package-mode device applied the change and advanced")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", pkgBefore))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			readCtx, readCancel := context.WithTimeout(harness.GetTestContext(), 30*time.Second)
			defer readCancel()
			content, err := packageAgent.ReadFile(readCtx, opsConfigPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(content).To(ContainSubstring("held-rollout-test"))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	// ----- Spec 4: Different OS target for image-mode ------------------------

	It("applies a different OS target to the image member while package-mode takes only configuration", func() {
		pkgBefore, err := harness.GetCurrentDeviceRenderedVersion(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		imgBefore, err := harness.GetCurrentDeviceRenderedVersion(imageDevice)
		Expect(err).ToNot(HaveOccurred())

		By("reading the image-mode device booted OS before the change")
		imgDevice, err := harness.GetDevice(imageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(imgDevice.Status).ToNot(BeNil())
		bootedOsBefore := imgDevice.Status.Os.Image

		By("pushing a guarded template with a different OS tag and new configuration")
		newRawImage := harness.GetDeviceImageRefForFleet(
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
			testutil.DeviceTags.V3,
		)
		newGuarded := fmt.Sprintf(osImageGuardFormat, newRawImage)
		newConfig, err := e2e.NewInlineConfigSpec(opsConfigName, []v1beta1.FileSpec{{
			Path:    opsConfigPath,
			Content: "mixed-fleet-ops=v3-config",
		}})
		Expect(err).ToNot(HaveOccurred())

		updatedSpec := v1beta1.DeviceSpec{
			Os:     &v1beta1.DeviceOsSpec{Image: newGuarded},
			Config: &[]v1beta1.ConfigProviderSpec{newConfig},
		}
		Expect(harness.CreateOrUpdateTestFleet(fleetName, opsFleetSpec(selector, updatedSpec))).To(Succeed())

		By("waiting for the image-mode device to boot the new OS version")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(imageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Os.Image).To(ContainSubstring(testutil.DeviceTags.V3),
				"the image-mode device must boot the new OS version")
			g.Expect(d.Status.Os.Image).ToNot(Equal(bootedOsBefore),
				"the booted OS must differ from the previous version")
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", imgBefore))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming the image-mode rendered spec carries the new OS image")
		imgAfter, err := harness.GetDevice(imageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(imgAfter.Spec).ToNot(BeNil())
		Expect(imgAfter.Spec.Os).ToNot(BeNil())
		Expect(imgAfter.Spec.Os.Image).To(Equal(newRawImage),
			"the guard must render the literal image for the image-mode device")

		By("verifying the package-mode device has no OS target but applied the new configuration")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
			g.Expect(renderedVersionOf(d)).To(BeNumerically(">", pkgBefore))
			if d.Spec != nil && d.Spec.Os != nil {
				g.Expect(d.Spec.Os.Image).To(BeEmpty())
			}
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			readCtx, readCancel := context.WithTimeout(harness.GetTestContext(), 30*time.Second)
			defer readCancel()
			content, err := packageAgent.ReadFile(readCtx, opsConfigPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(content).To(ContainSubstring("v3-config"))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming the fleet reports both devices UpToDate")
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(f.Status).ToNot(BeNil())
			g.Expect(f.Status.DevicesSummary).ToNot(BeNil())
			g.Expect(f.Status.DevicesSummary.Total).To(BeEquivalentTo(2))
			g.Expect(f.Status.DevicesSummary.UpdateStatus[string(v1beta1.DeviceUpdatedStatusUpToDate)]).
				To(BeEquivalentTo(2))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})
})

// ---------------------------------------------------------------------------
// 2. Reverse migration rollback
// ---------------------------------------------------------------------------

var _ = Describe("Reverse migration rollback", Ordered, Label("package-mode", "migration", "rollback", "slow"), func() {
	var (
		harness      *e2e.Harness
		imageHarness *e2e.Harness
		providers    *infra.Providers
		packageAgent *e2e.PackageModeAgent

		fleetName       string
		selector        v1beta1.LabelSelector
		legacyOsImage   string
		packageDevice   string
		imageDevice     string
		periodicStopped bool
	)

	BeforeAll(func() {
		harness = e2e.GetWorkerHarness()
		providers = setup.GetDefaultProviders()
		Expect(providers).ToNot(BeNil())
		Expect(providers.Lifecycle).ToNot(BeNil())

		orgID := requireExclusiveDeployment(harness, providers)

		By("holding the periodic worker down before rollback fixture exists")
		wasRunning, err := providers.Lifecycle.IsRunning(infra.ServicePeriodic)
		Expect(err).ToNot(HaveOccurred())
		Expect(wasRunning).To(BeTrue(),
			"the periodic worker must be running before this suite starts")
		DeferCleanup(func() {
			if !periodicStopped {
				return
			}
			Expect(providers.Lifecycle.Start(infra.ServicePeriodic)).To(Succeed())
			Expect(providers.Lifecycle.WaitForReady(infra.ServicePeriodic, opsPeriodicTimeout)).To(Succeed())
		})
		periodicStopped = true
		Expect(providers.Lifecycle.Stop(infra.ServicePeriodic)).To(Succeed())

		By("discarding the forward migration checkpoint")
		Expect(resetRollbackCheckpoints(providers, orgID)).To(Succeed())

		ctx := harness.GetTestContext()
		DeferCleanup(func() {
			Expect(harness.CleanUpTestResources(testutil.ResourceTypes[:]...)).To(Succeed())
		})
		fleetName = uniqueOpsName(rollbackFleetPrefix)
		selector = v1beta1.LabelSelector{
			MatchLabels: &map[string]string{rollbackLabelKey: fleetName},
		}
		legacyOsImage = harness.GetDeviceImageRefForFleet(
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
			testutil.DeviceTags.V2,
		)

		By("creating a fleet with an UNGUARDED OS image for forward migration")
		legacySpec, err := migrationDeviceSpec(legacyOsImage, opsConfigBefore)
		Expect(err).ToNot(HaveOccurred())
		Expect(harness.CreateOrUpdateTestFleet(fleetName, selector, legacySpec)).To(Succeed())
		DeferCleanup(func() {
			Expect(harness.DeleteFleetIgnoreNotFound(fleetName)).To(Succeed())
		})

		By("enrolling an image-mode device")
		workerID := GinkgoParallelProcess()*100 + 20
		imageHarness, err = e2e.NewTestHarnessWithVMPool(ctx, workerID)
		Expect(err).ToNot(HaveOccurred())
		imageHarness.SetTestContext(ctx)
		DeferCleanup(func() {
			imageHarness.PrintAgentLogsIfFailed()
			imageHarness.CaptureDeploymentLogsIfFailed()
			Expect(imageHarness.CleanUpAllTestResources()).To(Succeed())
		})
		Expect(imageHarness.SetupVMFromPoolAndStartAgent(workerID)).To(Succeed())
		imageDevice, _ = imageHarness.EnrollAndWaitForOnlineStatus(
			map[string]string{rollbackLabelKey: fleetName})
		DeferCleanup(func() { deleteDeviceIfNamed(harness, imageDevice) })
		Expect(imageDevice).ToNot(BeEmpty())

		By("enrolling a package-mode device")
		startCtx, startCancel := context.WithTimeout(ctx, opsEnrollTimeout)
		defer startCancel()
		packageAgent, err = e2e.StartPackageModeAgent(
			startCtx,
			e2e.GetAgentConfigDir(),
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
		)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCancel()
			if err := packageAgent.Stop(stopCtx); err != nil {
				GinkgoWriter.Printf("Stop(rollback package-mode agent): %v\n", err)
			}
		})
		packageDevice, err = e2e.EnrollPackageModeAgent(
			ctx, harness, packageAgent,
			map[string]string{rollbackLabelKey: fleetName},
			opsEnrollTimeout, opsPollInterval)
		DeferCleanup(func() { deleteDeviceIfNamed(harness, packageDevice) })
		Expect(err).ToNot(HaveOccurred())

		By("waiting for both devices to join the fleet")
		for _, did := range []string{packageDevice, imageDevice} {
			Eventually(func(g Gomega) {
				d, err := harness.GetDevice(did)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(lo.FromPtr(d.Metadata.Owner)).To(Equal("Fleet/" + fleetName))
			}, opsEnrollTimeout, opsPollInterval).Should(Succeed())
		}

		By("running the forward migration by starting the periodic worker")
		// periodicStopped stays true until the start succeeds, so a start that
		// fails after taking effect is still covered by the cleanup above.
		Expect(providers.Lifecycle.Start(infra.ServicePeriodic)).To(Succeed())
		periodicStopped = false
		Expect(providers.Lifecycle.WaitForReady(infra.ServicePeriodic, opsPeriodicTimeout)).To(Succeed())

		By("waiting for the migration to guard the fleet template")
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(f.Spec.Template.Spec.Os).ToNot(BeNil())
			g.Expect(f.Spec.Template.Spec.Os.Image).To(
				Equal(fmt.Sprintf(osImageGuardFormat, legacyOsImage)))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("waiting for the package-mode device to catch up after migration")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusUpToDate))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		// The periodic worker stays up: it also runs the rollout device
		// selection and disruption-budget reconcilers that dispatch the
		// rolled-back target to devices. The forward pass is one-shot, so once
		// its checkpoint reads "complete" it does not guard again.
		By("waiting for the forward migration checkpoint to reach completion")
		consumer := string(periodic.PeriodicTaskTypePackageModeTemplateMigration)
		Eventually(func(g Gomega) {
			checkpoint, err := readMigrationCheckpoint(providers, consumer, orgID)
			g.Expect(err).ToNot(HaveOccurred())
			phase, _ := checkpoint["phase"].(string)
			g.Expect(phase).To(Equal("complete"),
				"the forward pass must be complete before the rollback so it cannot re-guard")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpMigrationDiagnostics(harness, packageAgent, fleetName, packageDevice, imageDevice)
		}
	})

	It("removes the guard with --to-literal and verifies template and device convergence", func() {
		By("confirming the template currently has the guard")
		fleet, err := harness.GetFleet(fleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(fleet.Spec.Template.Spec.Os).ToNot(BeNil())
		Expect(fleet.Spec.Template.Spec.Os.Image).To(
			Equal(fmt.Sprintf(osImageGuardFormat, legacyOsImage)),
			"the template must have the guard before rollback")

		By("recording the image-mode device's template revision before the rollback")
		imgBefore, err := harness.GetDevice(imageDevice)
		Expect(err).ToNot(HaveOccurred())
		renderedTemplateBefore := lo.FromPtr(imgBefore.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedTemplateVersion]

		By("running the reverse migration via --to-literal")
		orgID, err := harness.GetOrganizationID()
		Expect(err).ToNot(HaveOccurred())

		opID := fmt.Sprintf("rollback-e2e-%d", time.Now().UnixNano())
		output, err := runMigrateCLI(harness, providers, orgID,
			"--to-literal", "--operation-id", opID)
		if err != nil {
			GinkgoWriter.Printf("migrate CLI output: %s\n", output)
		}
		Expect(err).ToNot(HaveOccurred(), "the --to-literal rollback must succeed")

		By("verifying the template now has the literal OS image (guard removed)")
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(f.Spec.Template.Spec.Os).ToNot(BeNil())
			g.Expect(f.Spec.Template.Spec.Os.Image).To(Equal(legacyOsImage),
				"rollback must restore the literal OS image")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("verifying the image-mode device consumed the rolled-back template and keeps its OS target")
		// The guard already rendered legacyOsImage for this device, so its OS
		// target alone cannot show that the rollback reached it. Require the
		// device to render the fleet's new template revision first.
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(fleetName)
			g.Expect(err).ToNot(HaveOccurred())
			fleetTemplate := lo.FromPtr(f.Metadata.Annotations)[v1beta1.FleetAnnotationTemplateVersion]
			g.Expect(fleetTemplate).ToNot(BeEmpty())

			d, err := harness.GetDevice(imageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Metadata.Annotations).ToNot(BeNil())
			renderedTemplate := (*d.Metadata.Annotations)[v1beta1.DeviceAnnotationRenderedTemplateVersion]
			g.Expect(renderedTemplate).To(Equal(fleetTemplate),
				"the device must render the fleet's current template revision")
			g.Expect(renderedTemplate).ToNot(Equal(renderedTemplateBefore),
				"the device must have moved past its pre-rollback template revision")
			g.Expect(d.Spec).ToNot(BeNil())
			g.Expect(d.Spec.Os).ToNot(BeNil())
			g.Expect(d.Spec.Os.Image).To(Equal(legacyOsImage))
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("verifying the package-mode device is OutOfDate from the restored literal OS target")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(d.Status).ToNot(BeNil())
			g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusOutOfDate),
				"the package-mode device must be OutOfDate after the guard is removed")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("confirming the rollback was not re-guarded by the running periodic worker")
		finalFleet, err := harness.GetFleet(fleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(finalFleet.Spec.Template.Spec.Os).ToNot(BeNil())
		Expect(finalFleet.Spec.Template.Spec.Os.Image).To(Equal(legacyOsImage),
			"the template must stay literal after the rollback")
	})
})

// ---------------------------------------------------------------------------
// 3. ResourceSync-owned fleet migration deferral
// ---------------------------------------------------------------------------

var _ = Describe("ResourceSync-owned fleet migration deferral", Ordered, Label("package-mode", "migration", "slow"), func() {
	var (
		harness      *e2e.Harness
		providers    *infra.Providers
		packageAgent *e2e.PackageModeAgent

		rsFleetName    string
		rsResourceSync string
		rsRepoName     string

		// A directly-managed control fleet with the same OS target but no
		// ResourceSync owner serves as a positive proof that the migration ran
		// and transformed at least one fleet.
		controlFleetName string
		controlSelector  v1beta1.LabelSelector

		packageDevice   string
		controlAgent    *e2e.PackageModeAgent
		controlDevice   string
		periodicStopped bool
	)

	BeforeAll(func() {
		harness = e2e.GetWorkerHarness()
		providers = setup.GetDefaultProviders()
		Expect(providers).ToNot(BeNil())
		Expect(providers.Lifecycle).ToNot(BeNil())

		orgID := requireExclusiveDeployment(harness, providers)

		By("holding the periodic worker down")
		wasRunning, err := providers.Lifecycle.IsRunning(infra.ServicePeriodic)
		Expect(err).ToNot(HaveOccurred())
		Expect(wasRunning).To(BeTrue())
		DeferCleanup(func() {
			if !periodicStopped {
				return
			}
			Expect(providers.Lifecycle.Start(infra.ServicePeriodic)).To(Succeed())
			Expect(providers.Lifecycle.WaitForReady(infra.ServicePeriodic, opsPeriodicTimeout)).To(Succeed())
		})
		periodicStopped = true
		Expect(providers.Lifecycle.Stop(infra.ServicePeriodic)).To(Succeed())

		By("discarding migration checkpoint")
		Expect(resetRollbackCheckpoints(providers, orgID)).To(Succeed())

		ctx := harness.GetTestContext()
		DeferCleanup(func() {
			Expect(harness.CleanUpTestResources(testutil.ResourceTypes[:]...)).To(Succeed())
		})

		rsFleetName = uniqueOpsName(rsFleetPrefix)
		rsRepoName = uniqueOpsName(rsGitRepoName)
		rsResourceSync = uniqueOpsName(rsSyncName)

		osImage := harness.GetDeviceImageRefForFleet(
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
			testutil.DeviceTags.V2,
		)

		fleetYAML := rsFleetYAML(rsFleetName, rsLabelKey, osImage)

		sshKeyPath, err := migrationAuxSvcs.GetGitSSHPrivateKeyPath()
		Expect(err).ToNot(HaveOccurred())
		sshKeyContent, err := migrationAuxSvcs.GetGitSSHPrivateKey()
		Expect(err).ToNot(HaveOccurred())

		gitConfig := e2e.GitServerConfig{
			Host: migrationAuxSvcs.GitServer.Host,
			Port: migrationAuxSvcs.GitServer.Port,
			User: "user",
		}

		By("setting up a git repo with fleet YAML")
		DeferCleanup(func() {
			Expect(harness.DeleteGitRepositoryOnServer(gitConfig, sshKeyPath, rsRepoName)).To(Succeed())
			Expect(deleteRepositoryIgnoreNotFound(harness, rsRepoName)).To(Succeed())
		})
		Expect(harness.SetupGitRepoWithContent(e2e.GitRepoSetupOpts{
			GitServer:     gitConfig,
			SSHKeyPath:    sshKeyPath,
			SSHKeyContent: sshKeyContent,
			InternalHost:  migrationAuxSvcs.GitServer.InternalHost,
			InternalPort:  migrationAuxSvcs.GitServer.InternalPort,
			RepoName:      rsRepoName,
			FilePath:      "fleet.yaml",
			Content:       fleetYAML,
			CommitMsg:     "add fleet with literal OS target",
		})).To(Succeed())

		By("creating the ResourceSync")
		rsSpec := v1beta1.ResourceSyncSpec{
			Repository:     rsRepoName,
			Path:           "/",
			TargetRevision: "main",
		}
		// One cleanup for both resources, in the only order that works: the
		// fleet DELETE answers 409 while the ResourceSync still owns it, and
		// the Git-authored fleet carries no test-id label, so the label sweep
		// would not remove it either. Registered before the ResourceSync is
		// created, so a failure part way through still cleans up.
		DeferCleanup(func() {
			Expect(harness.DeleteResourceSync(rsResourceSync)).To(Succeed())
			Expect(harness.DeleteFleetIgnoreNotFound(rsFleetName)).To(Succeed())
		})
		Expect(harness.CreateResourceSync(rsResourceSync, rsRepoName, rsSpec)).To(Succeed())

		By("waiting for the ResourceSync to create the fleet")
		Eventually(func(g Gomega) {
			f, err := harness.GetFleet(rsFleetName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(lo.FromPtr(f.Metadata.Owner)).To(
				Equal("ResourceSync/"+rsResourceSync),
				"the fleet must be owned by the ResourceSync")
			g.Expect(f.Spec.Template.Spec.Os).ToNot(BeNil())
			g.Expect(f.Spec.Template.Spec.Os.Image).To(Equal(osImage),
				"the fleet must have the literal OS image from Git")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("enrolling a package-mode device into the ResourceSync-owned fleet")
		startCtx, startCancel := context.WithTimeout(ctx, opsEnrollTimeout)
		defer startCancel()
		packageAgent, err = e2e.StartPackageModeAgent(
			startCtx,
			e2e.GetAgentConfigDir(),
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
		)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCancel()
			if err := packageAgent.Stop(stopCtx); err != nil {
				GinkgoWriter.Printf("Stop(rs package-mode agent): %v\n", err)
			}
		})
		packageDevice, err = e2e.EnrollPackageModeAgent(
			ctx, harness, packageAgent,
			map[string]string{rsLabelKey: rsFleetName},
			opsEnrollTimeout, opsPollInterval)
		DeferCleanup(func() { deleteDeviceIfNamed(harness, packageDevice) })
		Expect(err).ToNot(HaveOccurred())

		By("waiting for the package-mode device to join the ResourceSync-owned fleet")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(packageDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(lo.FromPtr(d.Metadata.Owner)).To(Equal("Fleet/" + rsFleetName))
		}, opsEnrollTimeout, opsPollInterval).Should(Succeed())

		// Create a directly-managed control fleet with the same literal OS
		// image. The migration must transform it, proving it ran. The migration
		// guards only fleets that own a package-mode device, so the control
		// fleet gets its own package-mode member; the ResourceSync member stays
		// in its original fleet.
		controlFleetName = uniqueOpsName(controlFleetPrefix)
		controlSelector = v1beta1.LabelSelector{
			MatchLabels: &map[string]string{controlLabelKey: controlFleetName},
		}
		controlSpec, err := migrationDeviceSpec(osImage, rsConfigContent)
		Expect(err).ToNot(HaveOccurred())
		Expect(harness.CreateOrUpdateTestFleet(controlFleetName, controlSelector, controlSpec)).To(Succeed())
		DeferCleanup(func() {
			Expect(harness.DeleteFleetIgnoreNotFound(controlFleetName)).To(Succeed())
		})

		By("enrolling a package-mode device into the control fleet")
		controlCtx, controlCancel := context.WithTimeout(ctx, opsEnrollTimeout)
		defer controlCancel()
		controlAgent, err = e2e.StartPackageModeAgent(
			controlCtx,
			e2e.GetAgentConfigDir(),
			migrationAuxSvcs.Registry.Host,
			migrationAuxSvcs.Registry.Port,
		)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCancel()
			if err := controlAgent.Stop(stopCtx); err != nil {
				GinkgoWriter.Printf("Stop(control package-mode agent): %v\n", err)
			}
		})
		controlDevice, err = e2e.EnrollPackageModeAgent(
			ctx, harness, controlAgent,
			map[string]string{controlLabelKey: controlFleetName},
			opsEnrollTimeout, opsPollInterval)
		DeferCleanup(func() { deleteDeviceIfNamed(harness, controlDevice) })
		Expect(err).ToNot(HaveOccurred())

		By("waiting for the control device to join its fleet and carry the OS-mode label")
		Eventually(func(g Gomega) {
			d, err := harness.GetDevice(controlDevice)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(lo.FromPtr(d.Metadata.Owner)).To(Equal("Fleet/" + controlFleetName))
			g.Expect(lo.FromPtr(d.Metadata.Labels)).To(HaveKey(v1beta1.DeviceLabelOsMode),
				"the server-managed OS-mode label must be present before the migration scans")
		}, opsEnrollTimeout, opsPollInterval).Should(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() && harness != nil {
			dumpMigrationDiagnostics(harness, packageAgent, rsFleetName, packageDevice, "")
		}
	})

	It("defers the ResourceSync-owned fleet and transforms the control fleet during forward migration", func() {
		By("reading the fleet templates and resource versions before migration")
		rsBefore, err := harness.GetFleet(rsFleetName)
		Expect(err).ToNot(HaveOccurred())
		rsImageBefore := rsBefore.Spec.Template.Spec.Os.Image
		rsGenBefore := lo.FromPtr(rsBefore.Metadata.Generation)

		controlBefore, err := harness.GetFleet(controlFleetName)
		Expect(err).ToNot(HaveOccurred())
		controlImageBefore := controlBefore.Spec.Template.Spec.Os.Image
		Expect(controlImageBefore).ToNot(ContainSubstring("{{"),
			"control fleet must start with a literal OS image")

		By("starting the periodic worker to run the forward migration")
		Expect(providers.Lifecycle.Start(infra.ServicePeriodic)).To(Succeed())
		Expect(providers.Lifecycle.WaitForReady(infra.ServicePeriodic, opsPeriodicTimeout)).To(Succeed())
		periodicStopped = false

		By("waiting for the migration checkpoint to reach completion")
		orgID, err := harness.GetOrganizationID()
		Expect(err).ToNot(HaveOccurred())
		consumer := string(periodic.PeriodicTaskTypePackageModeTemplateMigration)
		Eventually(func(g Gomega) {
			checkpoint, err := readMigrationCheckpoint(providers, consumer, orgID)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(checkpoint).ToNot(BeEmpty(),
				"the migration checkpoint must exist after the periodic worker runs")
			phase, _ := checkpoint["phase"].(string)
			g.Expect(phase).To(Equal("complete"),
				"the migration must report completion; a running checkpoint keeps this poll open")
		}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())

		By("stopping the periodic worker after migration completes")
		// Set before the stop is asked for: a stop that fails after the
		// server applied it would otherwise leave the flag false and the
		// cleanup would never restart the worker.
		periodicStopped = true
		Expect(providers.Lifecycle.Stop(infra.ServicePeriodic)).To(Succeed())

		By("verifying the control fleet WAS transformed (positive migration proof)")
		controlAfter, err := harness.GetFleet(controlFleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(controlAfter.Spec.Template.Spec.Os).ToNot(BeNil())
		Expect(controlAfter.Spec.Template.Spec.Os.Image).To(
			Equal(fmt.Sprintf(osImageGuardFormat, controlImageBefore)),
			"the control fleet must have been guarded by the migration")

		By("verifying the ResourceSync-owned fleet template is UNCHANGED")
		rsAfter, err := harness.GetFleet(rsFleetName)
		Expect(err).ToNot(HaveOccurred())
		Expect(rsAfter.Spec.Template.Spec.Os).ToNot(BeNil())
		Expect(rsAfter.Spec.Template.Spec.Os.Image).To(Equal(rsImageBefore),
			"the migration must defer the ResourceSync-owned fleet, leaving its template unchanged")
		Expect(lo.FromPtr(rsAfter.Metadata.Owner)).To(
			Equal("ResourceSync/"+rsResourceSync),
			"the fleet must still be owned by the ResourceSync after migration")
		Expect(lo.FromPtr(rsAfter.Metadata.Generation)).To(Equal(rsGenBefore),
			"the fleet generation must not change — no mutation occurred")

		By("confirming the migration checkpoint names the deferred fleet")
		checkpoint, err := readMigrationCheckpoint(providers, consumer, orgID)
		Expect(err).ToNot(HaveOccurred())
		deferredRaw, hasDef := checkpoint["deferred"]
		Expect(hasDef).To(BeTrue(), "the checkpoint must contain a 'deferred' field")
		deferredList, ok := deferredRaw.([]interface{})
		Expect(ok).To(BeTrue(), "the deferred field must be a list")
		found := false
		for _, entry := range deferredList {
			entryMap, ok := entry.(map[string]interface{})
			if !ok {
				continue
			}
			if name, _ := entryMap["name"].(string); name == rsFleetName {
				owner, _ := entryMap["owner"].(string)
				Expect(owner).To(HavePrefix("ResourceSync/"),
					"the deferred entry must reference a ResourceSync owner")
				found = true
				break
			}
		}
		Expect(found).To(BeTrue(),
			"the checkpoint must name the RS-owned fleet %q in its deferred list", rsFleetName)

		By("confirming the deferred fleet had eligible criteria (literal image, package-mode member)")
		Expect(rsImageBefore).ToNot(ContainSubstring("{{"),
			"the fleet must have had a literal (non-conditional) OS image, proving eligibility")
		d, err := harness.GetDevice(packageDevice)
		Expect(err).ToNot(HaveOccurred())
		Expect(lo.FromPtr(d.Metadata.Owner)).To(Equal("Fleet/"+rsFleetName),
			"the package-mode device must be in the RS-owned fleet, proving a package-mode member existed")
	})
})

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// waitForAgentUpdateError waits until the device reports the agent's own update
// failure (Updating condition with reason UpdateStateError) and the message names
// the expected culprit, so an unrelated OutOfDate cause cannot satisfy it.
func waitForAgentUpdateError(harness *e2e.Harness, deviceName, culprit string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		d, err := harness.GetDevice(deviceName)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(d.Status).ToNot(BeNil())
		g.Expect(d.Status.Updated.Status).To(Equal(v1beta1.DeviceUpdatedStatusOutOfDate))
		cond := v1beta1.FindStatusCondition(d.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		g.Expect(cond).ToNot(BeNil(), "the device must carry an Updating condition")
		g.Expect(cond.Reason).To(Equal(string(v1beta1.UpdateStateError)),
			"the agent must report an update error; condition=%+v", cond)
		g.Expect(cond.Message).To(ContainSubstring(culprit),
			"the update error must name %q", culprit)
		g.Expect(lo.FromPtr(d.Status.Updated.Info)).To(ContainSubstring(culprit))
	}, testutil.LONG_TIMEOUT, opsPollInterval).Should(Succeed())
}

func uniqueOpsName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// opsFleetSpec wraps a device spec and label selector into a FleetSpec with a
// rollout policy that enables the RolloutInProgress condition. A single batch
// with 100% limit and 100% success threshold is used so that the rollout
// completes only when every device converges and suspends when any device
// cannot reconcile within the timeout.
func opsFleetSpec(sel v1beta1.LabelSelector, devSpec v1beta1.DeviceSpec) v1beta1.FleetSpec {
	return opsFleetSpecWithTimeout(sel, devSpec, opsUpdateTimeout)
}

// opsFleetSpecWithTimeout is opsFleetSpec with an explicit default update
// timeout.
func opsFleetSpecWithTimeout(sel v1beta1.LabelSelector, devSpec v1beta1.DeviceSpec, updateTimeout string) v1beta1.FleetSpec {
	batchLimit := &v1beta1.Batch_Limit{}
	ExpectWithOffset(1, batchLimit.FromPercentage(v1beta1.Percentage("100%"))).To(Succeed())

	batch := v1beta1.Batch{
		Limit:            batchLimit,
		SuccessThreshold: lo.ToPtr(opsSuccessThreshold),
	}
	batchSeq := v1beta1.BatchSequence{
		Strategy: v1beta1.RolloutStrategyBatchSequence,
		Sequence: &[]v1beta1.Batch{batch},
	}
	deviceSel := &v1beta1.RolloutDeviceSelection{}
	ExpectWithOffset(1, deviceSel.FromBatchSequence(batchSeq)).To(Succeed())

	return v1beta1.FleetSpec{
		Selector: &sel,
		RolloutPolicy: &v1beta1.RolloutPolicy{
			DefaultUpdateTimeout: lo.ToPtr(v1beta1.Duration(updateTimeout)),
			DeviceSelection:      deviceSel,
			SuccessThreshold:     lo.ToPtr(opsSuccessThreshold),
		},
		Template: struct {
			Metadata *v1beta1.ObjectMeta "json:\"metadata,omitempty\""
			Spec     v1beta1.DeviceSpec  "json:\"spec\""
		}{
			Spec: devSpec,
		},
	}
}

// deleteRepositoryIgnoreNotFound removes a Repository resource and reports any
// status other than success or "already gone".
//
// SetupGitRepoWithContent creates both a Git remote and this Repository, so a
// cleanup that removes only the remote leaves the API resource behind in the
// shared exclusive deployment.
func deleteRepositoryIgnoreNotFound(harness *e2e.Harness, name string) error {
	resp, err := harness.Client.DeleteRepositoryWithResponse(harness.Context, name)
	if err != nil {
		return fmt.Errorf("deleting repository %s: %w", name, err)
	}
	if resp.StatusCode() != http.StatusOK && resp.StatusCode() != http.StatusNotFound {
		return fmt.Errorf("unexpected status deleting repository %s: %d", name, resp.StatusCode())
	}
	return nil
}

// readMigrationCheckpoint reads one organization's package-mode migration
// checkpoint straight from the datastore and returns its decoded contents.
//
// The checkpoints table keeps the payload as gzip-compressed bytea, so the
// value is read as hex and decompressed here; selecting it as text yields the
// raw deflate bytes rather than JSON. Completion is recorded as
// "phase":"complete", not as a boolean field.
func readMigrationCheckpoint(providers *infra.Providers, consumer, orgID string) (map[string]interface{}, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil {
		return nil, fmt.Errorf("organization %q is not a UUID: %w", orgID, err)
	}

	encoded, err := infra.QueryDB(providers, fmt.Sprintf(
		"SELECT encode(value, 'hex') FROM checkpoints WHERE consumer = '%s' AND key LIKE '%s/%%'",
		consumer, parsed.String()))
	if err != nil {
		return nil, err
	}
	return decodeCheckpointHex(encoded)
}

// decodeCheckpointHex turns the hex rendering of a stored checkpoint value
// into its decoded contents. An empty input means the checkpoint does not
// exist yet.
func decodeCheckpointHex(encoded string) (map[string]interface{}, error) {
	encoded = strings.TrimSpace(encoded)
	encoded = strings.TrimPrefix(encoded, "\\x")
	if encoded == "" {
		return nil, nil
	}

	compressed, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decoding checkpoint hex: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("opening checkpoint payload: %w", err)
	}
	defer func() { _ = zr.Close() }()

	payload, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("reading checkpoint payload: %w", err)
	}

	var checkpoint map[string]interface{}
	if err := json.Unmarshal(payload, &checkpoint); err != nil {
		return nil, fmt.Errorf("decoding checkpoint JSON: %w", err)
	}
	return checkpoint, nil
}

// resetRollbackCheckpoints deletes both the forward and reverse migration
// checkpoints for the given organization, so the next periodic run starts fresh.
func resetRollbackCheckpoints(providers *infra.Providers, orgID string) error {
	parsed, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil {
		return fmt.Errorf("organization %q is not a UUID: %w", orgID, err)
	}
	consumer := string(periodic.PeriodicTaskTypePackageModeTemplateMigration)
	_, err = infra.QueryDB(providers, fmt.Sprintf(
		"DELETE FROM checkpoints WHERE consumer = '%s' AND key LIKE '%s/%%'", consumer, parsed.String()))
	if err != nil {
		return err
	}
	_, err = infra.QueryDB(providers, fmt.Sprintf(
		"DELETE FROM checkpoints WHERE consumer LIKE 'os-guard-reverse-%%' AND key LIKE '%s/%%'", parsed.String()))
	return err
}

// runMigrateCLI runs the flightctl-migrate os-guards command against the
// deployment. It installs the flightctl-migrate binary in the API service pod and execs
// the command there, where the service config and database are accessible.
//
// Prerequisites: the API pod must accept exec and have a writable /tmp.
func runMigrateCLI(harness *e2e.Harness, providers *infra.Providers, orgID string, args ...string) (string, error) {
	// Both the Helm deployment and the Quadlet unit mount the API service
	// config at /root/.flightctl/config.yaml inside the API workload, which is
	// also the CLI's own default. The /etc/flightctl paths are kept only as a
	// fallback for a layout that places it there; probing them first found no
	// config on the documented deployments.
	serviceConfigPaths := []string{
		"/root/.flightctl/config.yaml",
		"/etc/flightctl/config.yaml",
		"/etc/flightctl/service-config.yaml",
	}

	cliPath := testutil.GetTopLevelDir() + "/bin/flightctl-migrate"
	cliData, err := readBinaryFile(cliPath)
	if err != nil {
		return "", fmt.Errorf("read flightctl-migrate binary at %s: %w", cliPath, err)
	}
	_, err = providers.Infra.ExecInServiceWithStdin(infra.ServiceAPI,
		[]string{"sh", "-c", "cat > /tmp/flightctl-migrate-e2e && chmod +x /tmp/flightctl-migrate-e2e"},
		bytes.NewReader(cliData))
	if err != nil {
		return "", fmt.Errorf("install flightctl-migrate in API pod: %w", err)
	}

	var configPath string
	for _, p := range serviceConfigPaths {
		out, err := providers.Infra.ExecInService(infra.ServiceAPI,
			[]string{"test", "-f", p})
		if err == nil && !strings.Contains(out, "error") {
			configPath = p
			break
		}
	}
	if configPath == "" {
		return "", fmt.Errorf("no service config found at %v", serviceConfigPaths)
	}

	fullArgs := []string{"/tmp/flightctl-migrate-e2e", "os-guards",
		"--org-id", orgID, "--service-config", configPath}
	fullArgs = append(fullArgs, args...)

	return providers.Infra.ExecInService(infra.ServiceAPI, fullArgs)
}

func readBinaryFile(path string) ([]byte, error) {
	return os.ReadFile(path) //nolint:gosec // G304: test-controlled path to our own build output
}

func rsFleetYAML(name, labelKey, osImage string) string {
	return fmt.Sprintf(`apiVersion: v1beta1
kind: Fleet
metadata:
  name: %s
spec:
  selector:
    matchLabels:
      %s: %s
  template:
    metadata:
      labels: {}
    spec:
      os:
        image: %s
      config:
        - name: rs-inline-config
          configType: InlineConfigProviderSpec
          inline:
            - path: /etc/flightctl/rs-test.conf
              content: %s
`, name, labelKey, name, osImage, rsConfigContent)
}
