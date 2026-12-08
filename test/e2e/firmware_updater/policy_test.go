package firmware_updater_test

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/updatercatalog"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

//go:embed testdata/catalog-release.json
var catalogReleaseFixture []byte

type catalogFixture struct {
	config updatercatalog.AdministratorConfig
}

func newCatalogFixture() *catalogFixture {
	return &catalogFixture{config: updatercatalog.AdministratorConfig{APIVersion: "firmware-catalog/v1"}}
}

func newCatalogRelease(name string) updatercatalog.ReleaseBinding {
	var release updatercatalog.ReleaseBinding
	Expect(json.Unmarshal(catalogReleaseFixture, &release)).To(Succeed())
	release.Name = name
	return release
}

func (c *catalogFixture) approve(release updatercatalog.ReleaseBinding) {
	c.config.Releases = append(c.config.Releases, release)
}

func (c *catalogFixture) activate(ctx context.Context) int64 {
	GinkgoHelper()
	c.config.Revision++
	document, err := json.Marshal(c.config)
	Expect(err).NotTo(HaveOccurred())
	_, err = updatercatalog.ParseAdministratorConfig(document)
	Expect(err).NotTo(HaveOccurred(), "the catalog fixture must pass administrator configuration validation")
	if err := setup.GetDefaultProviders().UpdaterCatalog.Activate(ctx,
		os.Getenv(releaseEnv), os.Getenv(chartEnv), c.config.Revision, document); err != nil {
		// A failed rollout leaves later specs without a known catalog head.
		AbortSuite(fmt.Sprintf("could not activate the dedicated test catalog: %v", err))
	}
	return c.config.Revision
}

func firmwareIntent(release updatercatalog.ReleaseBinding) v1beta1.FirmwareSpec {
	return v1beta1.FirmwareSpec{
		Profile: "catalog-test",
		Updater: v1beta1.FirmwareUpdaterSpec{
			Name: release.Name, Version: release.Version, Config: map[string]any{"channel": "stable"},
		},
		Components: []v1beta1.FirmwareComponentSpec{{
			Name: "system", Version: v1beta1.FirmwareVersionConstraints{Latest: new(true)},
		}},
		Overlays: []v1beta1.FirmwareOverlaySpec{},
	}
}

func enrollWithFirmwareIntent(ctx context.Context, harness *e2e.Harness, intent v1beta1.FirmwareSpec) string {
	GinkgoHelper()
	deviceID, _ := harness.EnrollAndWaitForOnlineStatus()
	// The shared rendered-version wait prints resource diffs. Keep the
	// positive-path fixture's public response private until it is checked.
	Eventually(func(g Gomega) {
		device, err := harness.GetDevice(deviceID)
		g.Expect(err == nil && device != nil && device.Status != nil).To(BeTrue(), "read the device before setting firmware intent")
		g.Expect(device.Status.Updated.Status == v1beta1.DeviceUpdatedStatusUpToDate).To(BeTrue(), "device should have applied its initial target")
		_, err = e2e.GetRenderedVersion(device)
		g.Expect(err == nil).To(BeTrue(), "device should report a rendered version")
	}, util.DURATION_TIMEOUT, util.POLLING).Should(Succeed())
	patch := v1beta1.PatchRequest{{Op: "add", Path: "/spec/firmware", Value: intent}}
	response, err := harness.Client.PatchDeviceWithApplicationJSONPatchPlusJSONBodyWithResponse(ctx, deviceID, patch)
	Expect(err == nil && response != nil).To(BeTrue(), "firmware intent write must return an API response")
	Expect(response.StatusCode()).To(Equal(http.StatusOK), "the Device API should admit the approved intent")
	Eventually(func(g Gomega) {
		device, err := harness.GetDevice(deviceID)
		g.Expect(err == nil && device != nil && device.Spec != nil).To(BeTrue(), "read accepted device spec")
		g.Expect(device.Spec.Firmware != nil).To(BeTrue(), "the approved intent should persist after the write")
		g.Expect(reflect.DeepEqual(device.Spec.Firmware.Updater, intent.Updater)).To(BeTrue(), "the approved updater selection and configuration should persist")
	}, util.TIMEOUT, util.POLLING).Should(Succeed())
	return deviceID
}

func catalogPolicyBinding(release updatercatalog.ReleaseBinding) policy.Binding {
	GinkgoHelper()
	// The catalog sorts descriptor object keys before recording the immutable binding.
	raw, err := json.Marshal(release)
	Expect(err).NotTo(HaveOccurred())
	var descriptor any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	Expect(dec.Decode(&descriptor)).To(Succeed())
	canonical, err := json.Marshal(descriptor)
	Expect(err).NotTo(HaveOccurred())
	return policy.Binding{
		Name: release.Name, Version: release.Version,
		DescriptorDigest: policy.Hash(canonical), Descriptor: canonical,
	}
}

func waitForPolicy(harness *e2e.Harness, revision int64, digest string) policy.View {
	GinkgoHelper()
	var view policy.View
	Eventually(func(g Gomega) {
		var err error
		view, err = readRetainedPolicy(harness)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(view.Revision).To(Equal(revision))
		if digest != "" {
			g.Expect(view.Digest).To(Equal(digest))
		}
	}, util.LONG_TIMEOUT, util.LONG_POLLING).Should(Succeed())
	return view
}

func baselinePolicy(harness *e2e.Harness, revision int64, release updatercatalog.ReleaseBinding) (policy.View, policy.Document) {
	GinkgoHelper()
	view := waitForPolicy(harness, revision, "")
	document, err := policy.Decode(view)
	Expect(err).NotTo(HaveOccurred())
	expected := catalogPolicyBinding(release)
	Expect(slices.ContainsFunc(document.Bindings, func(binding policy.Binding) bool {
		return binding.Name == expected.Name && binding.Version == expected.Version && binding.DescriptorDigest == expected.DescriptorDigest
	})).To(BeTrue(), "baseline policy must contain the selected release binding")
	for _, tombstone := range document.Tombstones {
		Expect(tombstone.Name == release.Name && tombstone.Version == release.Version).To(BeFalse(), "selected release must be approved in the baseline policy")
	}
	return view, document
}

func readGuestBootID(ctx context.Context, harness *e2e.Harness) string {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx, []string{"cat", "/proc/sys/kernel/random/boot_id"}, nil)
	Expect(err).NotTo(HaveOccurred())
	bootID := strings.TrimSpace(out.String())
	Expect(bootID).NotTo(BeEmpty())
	return bootID
}

func verifyCatalogPolicyRefresh(ctx context.Context, catalog *catalogFixture) {
	GinkgoHelper()
	harness := e2e.GetWorkerHarness()
	testID := harness.GetTestIDFromContext()

	By("Creating a repository credential canary and activating the baseline catalog")
	repoName, username, canary := "firmware-source-"+testID, "catalog-e2e", uuid.NewString()
	// The Repository is test labeled. The harness deletes it after its Device reference.
	_, err := harness.CreateHTTPRepository(repoName, "https://example.invalid/firmware", &username, &canary)
	Expect(err == nil).To(BeTrue(), "create the test HTTP repository")
	const configSchema = `{"type":"object","properties":{"channel":{"type":"string"},"sourceRepository":{"type":"string"}},"required":["channel","sourceRepository"],"additionalProperties":false}`
	release := newCatalogRelease("catalog-" + testID)
	release.Schemas.Config = updatercatalog.SchemaDocument{Bytes: configSchema, Digest: policy.Hash([]byte(configSchema))}
	release.ReferencePaths = []updatercatalog.ReferencePath{{Path: "sourceRepository", Kind: common.FirmwareReferenceArtifact}}
	catalog.approve(release)
	revision := catalog.activate(ctx)

	By("Enrolling the device and observing the agent's first policy receipt")
	intent := firmwareIntent(release)
	intent.Updater.Config["sourceRepository"] = repoName
	deviceID := enrollWithFirmwareIntent(ctx, harness, intent)
	baselineView, document := baselinePolicy(harness, revision, release)
	response, err := harness.Client.GetDeviceWithResponse(ctx, deviceID)
	Expect(err == nil && response != nil && response.JSON200 != nil).To(BeTrue(), "read baseline device")
	assertRedactedEvidence(response.Body, canary, baselineView, "baseline Device API response")
	baseline := response.JSON200
	Expect(baseline.Spec != nil && baseline.Status != nil).To(BeTrue(), "record the baseline device spec and status")
	Expect(baseline.Version()).NotTo(BeEmpty(), "record the server rendered target")
	Expect(baseline.Status.Os.Image).NotTo(BeEmpty(), "record the running OS image")
	bootID := readGuestBootID(ctx, harness)

	By("Activating an additional release while leaving device intent unchanged")
	added := newCatalogRelease("catalog-added-" + testID)
	catalog.approve(added)
	nextRevision := catalog.activate(ctx)
	// Derive the expected policy from the retained history and the approved addition.
	expected, err := policy.New(nextRevision, append(document.Bindings, catalogPolicyBinding(added)), document.Tombstones)
	Expect(err).NotTo(HaveOccurred())
	waitForPolicy(harness, expected.Revision, expected.Digest)

	By("Checking that policy refresh leaves the target, OS and boot unchanged")
	response, err = harness.Client.GetDeviceWithResponse(ctx, deviceID)
	Expect(err == nil && response != nil && response.JSON200 != nil).To(BeTrue(), "read the public device after refresh")
	assertRedactedEvidence(response.Body, canary, expected, "Device API response and status diagnostics")
	current := response.JSON200
	Expect(current.Status).NotTo(BeNil())
	Expect(current.Version()).To(Equal(baseline.Version()))
	Expect(current.Status.Config.RenderedVersion).To(Equal(baseline.Status.Config.RenderedVersion))
	Expect(current.Status.Os.Image).To(Equal(baseline.Status.Os.Image))
	Expect(current.Status.Os.ImageDigest).To(Equal(baseline.Status.Os.ImageDigest))
	Expect(readGuestBootID(ctx, harness)).To(Equal(bootID))
	Expect(reflect.DeepEqual(current.Spec, baseline.Spec)).To(BeTrue(), "policy refresh must preserve the accepted device spec")

	By("Checking the public device events for private policy and credential data")
	selector := "involvedObject.name=" + deviceID
	params := v1beta1.ListEventsParams{FieldSelector: &selector}
	for {
		events, err := harness.Client.ListEventsWithResponse(ctx, &params)
		Expect(err == nil && events != nil && events.JSON200 != nil).To(BeTrue(), "list public device events")
		assertRedactedEvidence(events.Body, canary, expected, "Device API events")
		params.Continue = events.JSON200.Metadata.Continue
		if params.Continue == nil || *params.Continue == "" {
			break
		}
	}
}

func assertRedactedEvidence(data []byte, canary string, expected policy.View, source string) {
	GinkgoHelper()
	privateValues := []string{
		canary, base64.StdEncoding.EncodeToString([]byte(canary)),
		policy.Version, expected.Digest, base64.StdEncoding.EncodeToString(expected.Document),
	}
	for _, value := range privateValues {
		Expect(bytes.Contains(data, []byte(value))).To(BeFalse(), "%s must omit private policy and credential data", source)
	}
}
