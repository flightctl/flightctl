package firmware_updater_test

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentconfig "github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/service/updatercatalog"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

//go:embed testdata/catalog-release.json
var catalogReleaseFixture []byte

var _ = Describe("Firmware updater catalog and policy", Serial, Label("firmware-updater"), func() {
	catalog := updatercatalog.AdministratorConfig{APIVersion: "firmware-catalog/v1"}

	Context("administrator catalog", func() {
		DescribeTable("rejects invalid firmware intent without changing the rendered version",
			func(ctx SpecContext, changeUpdater func(*v1beta1.FirmwareUpdaterSpec), field, reason string) {
				harness := e2e.GetWorkerHarness()

				By("Activating an approved catalog release for this spec")
				var release updatercatalog.ReleaseBinding
				Expect(json.Unmarshal(catalogReleaseFixture, &release)).To(Succeed())
				release.Name = "catalog-" + harness.GetTestIDFromContext()
				catalog.Revision++
				catalog.Releases = append(catalog.Releases, release)
				document, err := json.Marshal(catalog)
				Expect(err).NotTo(HaveOccurred())
				if err := setup.GetDefaultProviders().UpdaterCatalog.Activate(ctx,
					os.Getenv(releaseEnv), os.Getenv(chartEnv), catalog.Revision, document); err != nil {
					// Later specs must build on a catalog whose accepted state is known.
					AbortSuite(fmt.Sprintf("could not activate the dedicated test catalog: %v", err))
				}

				By("Enrolling a device and recording its baseline rendered version")
				deviceID, _ := harness.EnrollAndWaitForOnlineStatus()
				baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
				Expect(err).NotTo(HaveOccurred())

				By("Submitting the invalid firmware intent through the Device API")
				firmware := v1beta1.FirmwareSpec{
					Profile: "catalog-test",
					Updater: v1beta1.FirmwareUpdaterSpec{
						Name: release.Name, Version: release.Version, Config: map[string]any{"channel": "stable"},
					},
					Components: []v1beta1.FirmwareComponentSpec{{
						Name: "system", Version: v1beta1.FirmwareVersionConstraints{Latest: new(true)},
					}},
					Overlays: []v1beta1.FirmwareOverlaySpec{},
				}
				changeUpdater(&firmware.Updater)
				patch := v1beta1.PatchRequest{{Op: "add", Path: "/spec/firmware", Value: firmware}}
				result, err := harness.Client.PatchDeviceWithApplicationJSONPatchPlusJSONBodyWithResponse(ctx, deviceID, patch)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.StatusCode()).To(Equal(http.StatusBadRequest))
				Expect(result.JSON400).NotTo(BeNil())
				Expect(result.JSON400.Message).To(And(ContainSubstring(field), ContainSubstring(reason)))

				By("Observing unchanged firmware intent and rendered version through the public API")
				Consistently(func(g Gomega) {
					device, err := harness.GetDevice(deviceID)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(device.Spec).NotTo(BeNil())
					g.Expect(device.Spec.Firmware).To(BeNil())
					renderedVersion, err := e2e.GetRenderedVersion(device)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(renderedVersion).To(Equal(baseline))
				}, time.Duration(agentconfig.DefaultSpecFetchInterval), util.POLLING).Should(Succeed())
			},
			Entry("when an exact release is unapproved",
				func(updater *v1beta1.FirmwareUpdaterSpec) { updater.Version = "2.0.0" },
				"spec.firmware.updater", "not found"),
			Entry("when approved release configuration violates its schema",
				func(updater *v1beta1.FirmwareUpdaterSpec) { updater.Config["channel"] = 1 },
				"spec.firmware.updater.config.channel", "expected string"),
		)
	})
})
