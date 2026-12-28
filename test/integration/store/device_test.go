package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	enrollmentrequeststore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	"github.com/flightctl/flightctl/internal/store/selector"
	vulnerabilityfindingstore "github.com/flightctl/flightctl/internal/store/vulnerabilityfinding"
	"github.com/flightctl/flightctl/internal/util"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var (
	suiteCtx         context.Context
	updateStageCases = []struct {
		name, reason, version string
		updated               api.DeviceUpdatedStatusType
		conditionStatus       api.ConditionStatus
		summary               api.DeviceSummaryStatusType
	}{
		{"stage-01-downloading", "Preparing", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusOnline},
		{"stage-02-staged", "ReadyToUpdate", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusOnline},
		{"stage-03-applying", "ApplyingUpdate", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusOnline},
		{"stage-04-rebooting", "Rebooting", "v1.5.0", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-05-rollback-reboot", "RollingBack", "v1.5.0", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-06-staged", "ReadyToUpdate", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusOnline},
		{"stage-07-old-reboot", "Rebooting", "v1.4.9", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-08-rc-reboot", "Rebooting", "v1.5.0-rc1", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-08-unknown-reboot", "Rebooting", "unknown-dirty", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-09-disconnected", "Preparing", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusUnknown},
		{"stage-10-terminal", "Error", "", api.DeviceUpdatedStatusOutOfDate, api.ConditionStatusFalse, api.DeviceSummaryStatusOnline},
		{"stage-11-false-condition", "Preparing", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusFalse, api.DeviceSummaryStatusOnline},
		{"stage-12-valid-build-reboot", "Rebooting", "v1.5.0+build.1", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-13-invalid-build-reboot", "Rebooting", "v1.5.0+bad..meta", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-14-unavailable-reason", "Retrying", "", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusOnline},
		{"stage-16-beta-reboot", "Rebooting", "v1.5.0-beta1", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-17-leading-zero-reboot", "Rebooting", "v01.5.0", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
		{"stage-18-disconnected-reboot", "Rebooting", "v1.5.0", api.DeviceUpdatedStatusUpdating, api.ConditionStatusTrue, api.DeviceSummaryStatusRebooting},
	}
	updateStageChecks = []struct {
		stage string
		want  []string
	}{
		{"Downloading", []string{"stage-01-downloading"}},
		{"Staged", []string{"stage-02-staged", "stage-06-staged"}},
		{"Applying", []string{"stage-03-applying"}},
		{"Rebooting", []string{"stage-04-rebooting", "stage-08-rc-reboot", "stage-08-unknown-reboot", "stage-12-valid-build-reboot"}},
		{"RollingBack", []string{"stage-05-rollback-reboot"}},
	}
)

func TestStore(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Store Suite")
}

var _ = BeforeSuite(func() {
	suiteCtx = testutil.InitSuiteTracerForGinkgo("Store Suite")
	Expect(integrationstack.EnsureRunning(suiteCtx)).To(Succeed())
})

func seedStatusVersion(ctx context.Context, s devicestore.Store, orgId uuid.UUID, name string, version int64, appName string) {
	status := api.NewDeviceStatus()
	status.AgentStatusVersion = &version
	status.Applications = []api.DeviceApplicationStatus{{
		Name: appName, Ready: "1/1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
	}}
	device := api.Device{Metadata: api.ObjectMeta{Name: &name}, Status: &status}
	_, _, err := s.UpdateStatus(ctx, orgId, &device, nil)
	Expect(err).ToNot(HaveOccurred())
}

func mutateCreateOrReplace(ctx context.Context, s devicestore.Store, orgId uuid.UUID, device *api.Device) (*api.Device, *api.Device, bool, error) {
	name := lo.FromPtr(device.Metadata.Name)
	return s.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if m.Device == nil {
			m.Device = device
			return nil
		}
		if device.Spec != nil {
			m.Device.Spec = device.Spec
		}
		if device.Status != nil {
			m.Device.Status = device.Status
		}
		store.ApplyObjectMetaUpdate(&m.Device.Metadata, &device.Metadata, nil)
		return nil
	})
}

var _ = Describe("DeviceStore create", func() {
	var (
		log               *logrus.Logger
		ctx               context.Context
		orgId             uuid.UUID
		devStore          devicestore.Store
		organizationStore organizationstore.Store
		cfg               *config.Config
		db                *gorm.DB
		dbName            string
		numDevices        int
		called            bool
		callback          store.EventCallback
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		numDevices = 3
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		devStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		organizationStore = organizationstore.NewOrganizationStore(db)
		called = false
		callback = store.EventCallback(func(ctx context.Context, resourceKind api.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
			called = true
		})

		orgId = uuid.New()
		err = testutil.CreateTestOrganization(ctx, organizationStore, orgId)
		Expect(err).ToNot(HaveOccurred())

		testutil.CreateTestDevices(ctx, 3, devStore, orgId, nil, false)
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("When rendered resources are published it should encrypt them and reject partial writes", func() {
		const payload = `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"device","password":"resource-store-sentinel"},"consumers":[{"type":"os"}]}]}]`
		const name = "rendered-resources"
		device := &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), Annotations: &map[string]string{domain.DeviceAnnotationRenderedVersion: "1"}}, Spec: &domain.DeviceSpec{}}
		_, err := devStore.Create(ctx, orgId, device, &devicestore.DeviceRendered{ConfigResources: payload, OsImage: "old-image"})
		Expect(err).ToNot(HaveOccurred())
		var before model.Device
		Expect(db.First(&before, "org_id = ? AND name = ?", orgId, name).Error).To(Succeed())
		Expect(string(before.RenderedConfigResources.Data)).ToNot(ContainSubstring("resource-store-sentinel"))
		Expect(string(before.RenderedConfigResources.Data)).To(ContainSubstring("enc:v1:default:"))
		rendered, err := devStore.GetRendered(ctx, orgId, name, nil, "")
		Expect(err).ToNot(HaveOccurred())
		data, err := json.Marshal(rendered.Spec.ConfigResources)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(MatchJSON(payload))
		_, _, _, err = devStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
			(*m.Device.Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion] = "2"
			// PostgreSQL JSONB rejects a NUL character in the same UPDATE.
			(*m.Device.Metadata.Annotations)["invalid"] = "\x00"
			m.Rendered = &devicestore.DeviceRendered{Config: `[]`, ConfigResources: `[]`, Applications: `[]`, OsImage: "rejected-image", DeltaImage: lo.ToPtr("new-hint")}
			return nil
		})
		Expect(err).To(HaveOccurred())
		var after model.Device
		Expect(db.First(&after, "org_id = ? AND name = ?", orgId, name).Error).To(Succeed())
		Expect(after.RenderedConfigResources).To(Equal(before.RenderedConfigResources))
		Expect(after.RenderedConfig).To(Equal(before.RenderedConfig))
		Expect(after.RenderedApplications).To(Equal(before.RenderedApplications))
		Expect(after.RenderedOs).To(Equal(before.RenderedOs))
		Expect(after.Annotations).To(Equal(before.Annotations))
		Expect(after.RenderTimestamp).To(Equal(before.RenderTimestamp))
		Expect(devStore.UpdateAnnotations(ctx, orgId, name, map[string]string{"test": "unchanged-resources"}, nil)).To(Succeed())
		Expect(db.First(&after, "org_id = ? AND name = ?", orgId, name).Error).To(Succeed())
		Expect(after.RenderedConfigResources).To(Equal(before.RenderedConfigResources))
	})

	It("Mutate device create mode race", func() {
		imageName := "tv"
		device := api.Device{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("newresourcename"),
			},
			Spec: &api.DeviceSpec{
				Os: &api.DeviceOsSpec{Image: imageName},
			},
			Status: nil,
		}

		raceCalled := false
		race := func() {
			if raceCalled {
				return
			}
			raceCalled = true
			result := db.WithContext(ctx).Create(&model.Device{Resource: model.Resource{OrgID: orgId, Name: "newresourcename", ResourceVersion: lo.ToPtr(int64(1))}, Spec: model.MakeJSONField(api.DeviceSpec{})})
			Expect(result.Error).ToNot(HaveOccurred())
		}
		devStore.SetIntegrationTestCreateOrUpdateCallback(race)

		_, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)

		if callback != nil {

			callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, created, err)

		}
		Expect(err).ToNot(HaveOccurred())
		Expect(created).To(BeFalse())
	})

	It("Mutate device update mode race", func() {
		status := api.NewDeviceStatus()
		device := api.Device{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("mydevice-1"),
			},
			Spec: &api.DeviceSpec{
				Os: &api.DeviceOsSpec{
					Image: "newos",
				},
			},
			Status: &status,
		}

		raceCalled := false
		race := func() {
			if raceCalled {
				return
			}
			otherupdate := api.Device{Metadata: api.ObjectMeta{Name: lo.ToPtr("mydevice-1")}, Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "bah"}}}
			device, err := model.NewDeviceFromApiResource(&otherupdate)
			Expect(err).ToNot(HaveOccurred())
			device.Name = ""
			device.ResourceVersion = lo.ToPtr(int64(5))
			result := db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ? AND name = ?", orgId, "mydevice-1").Updates(device)
			Expect(result.Error).ToNot(HaveOccurred())
		}
		devStore.SetIntegrationTestCreateOrUpdateCallback(race)

		dev, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)

		if callback != nil {

			callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, dev, created, err)

		}
		Expect(err).ToNot(HaveOccurred())
		Expect(created).To(Equal(false))
		Expect(dev.ApiVersion).To(Equal(model.DeviceAPIVersion()))
		Expect(dev.Kind).To(Equal(api.DeviceKind))
		Expect(dev.Spec.Os.Image).To(Equal("newos"))
		Expect(dev.Metadata.ResourceVersion).ToNot(BeNil())
		Expect(*dev.Metadata.ResourceVersion).To(Equal("6"))
	})

	It("Mutate updates owned device (ownership enforced in service)", func() {
		dev, err := devStore.Get(ctx, orgId, "mydevice-1")
		Expect(err).ToNot(HaveOccurred())
		dev.Metadata.Owner = lo.ToPtr("newowner")
		dev.Spec.Os.Image = "oldos"
		dev, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, dev)
		if callback != nil {
			callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, dev, false, err)
		}
		Expect(err).ToNot(HaveOccurred())
		Expect(called).To(BeTrue())

		dev.Spec.Os.Image = "newos"
		updated, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, dev)
		if callback != nil {
			callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, updated, false, err)
		}
		Expect(err).ToNot(HaveOccurred())
		Expect(updated.Spec.Os.Image).To(Equal("newos"))
	})

	Context("Device store", func() {
		It("Get device success", func() {
			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(*dev.Metadata.Name).To(Equal("mydevice-1"))
		})

		It("Get device - not found error", func() {
			_, err := devStore.Get(ctx, orgId, "nonexistent")
			Expect(err).To(HaveOccurred())
			Expect(err).Should(MatchError(flterrors.ErrResourceNotFound))
		})

		It("Get device - wrong org - not found error", func() {
			badOrgId, _ := uuid.NewUUID()
			_, err := devStore.Get(ctx, badOrgId, "mydevice-1")
			Expect(err).To(HaveOccurred())
			Expect(err).Should(MatchError(flterrors.ErrResourceNotFound))
		})

		It("When UpdateStatus omits DeltaEligible it should leave the field unset on Get", func() {
			name := "delta-eligible-omitted"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			status := api.NewDeviceStatus()
			status.Capabilities = &api.DeviceCapabilities{OsMode: lo.ToPtr(api.OsModeImage)}
			device := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   &status,
			}
			_, _, err := devStore.UpdateStatus(ctx, orgId, &device, nil)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status).ToNot(BeNil())
			Expect(got.Status.Capabilities).ToNot(BeNil())
			Expect(got.Status.SystemInfo.DeltaEligible).To(BeNil())
			Expect(got.Status.SystemInfo.BootcVersion).To(BeNil())
			Expect(got.Status.SystemInfo.OciDeltaVersion).To(BeNil())
		})

		It("When a status write carries a higher agent status version it should store it", func() {
			name := "status-version-accepted"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			seedStatusVersion(ctx, devStore, orgId, name, 100, "old-app")

			nextVersion := int64(101)
			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			update.Status.AgentStatusVersion = &nextVersion
			update.Status.Applications = []api.DeviceApplicationStatus{{
				Name: "new-app", Ready: "1/1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
			}}
			_, _, err := devStore.UpdateStatus(ctx, orgId, &update, nil)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.AgentStatusVersion).To(Equal(&nextVersion))
			Expect(got.Status.Applications).To(HaveLen(1))
			Expect(got.Status.Applications[0].Name).To(Equal("new-app"))
		})

		It("When a status write carries an equal or lower agent status version it should reject it without writing", func() {
			name := "status-version-stale"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			seedStatusVersion(ctx, devStore, orgId, name, 101, "old-app")

			for _, version := range []int64{101, 100} {
				update := api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Status:   lo.ToPtr(api.NewDeviceStatus()),
				}
				update.Status.AgentStatusVersion = &version
				update.Status.Applications = []api.DeviceApplicationStatus{{
					Name: "new-app", Ready: "1/1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
				}}
				_, _, err := devStore.UpdateStatus(ctx, orgId, &update, nil)
				Expect(errors.Is(err, flterrors.ErrStaleStatusVersion)).To(BeTrue(), "version %d should be rejected", version)
			}

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(101))))
			Expect(got.Status.Applications).To(HaveLen(1))
			Expect(got.Status.Applications[0].Name).To(Equal("old-app"))
		})

		It("When a legacy status write omits the agent status version it should preserve the stored version", func() {
			name := "status-version-legacy"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			seedStatusVersion(ctx, devStore, orgId, name, 101, "old-app")

			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			update.Status.Applications = []api.DeviceApplicationStatus{{
				Name: "new-app", Ready: "1/1", Status: api.ApplicationStatusRunning, AppType: api.AppTypeContainer,
			}}
			_, _, err := devStore.UpdateStatus(ctx, orgId, &update, nil)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.AgentStatusVersion).To(Equal(lo.ToPtr(int64(101))))
			Expect(got.Status.Applications[0].Name).To(Equal("new-app"))
		})

		It("When a status version is stale it should reject before the status merge runs", func() {
			name := "status-version-before-merge"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			seedStatusVersion(ctx, devStore, orgId, name, 300, "old-app")

			version := int64(299)
			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			update.Status.AgentStatusVersion = &version
			mergeCalls := 0
			_, _, err := devStore.UpdateStatus(ctx, orgId, &update, nil, devicestore.WithStatusMerge(func(current *api.Device) (*api.DeviceStatus, error) {
				mergeCalls++
				return nil, errors.New("status merge must not run for a stale version")
			}))
			Expect(errors.Is(err, flterrors.ErrStaleStatusVersion)).To(BeTrue())
			Expect(mergeCalls).To(Equal(0))
		})

		It("When service conditions change they should be written with the status and other service fields preserved", func() {
			name := "status-service-conditions"
			specValid := api.Condition{
				Type: api.ConditionTypeDeviceSpecValid, Status: api.ConditionStatusTrue,
				Reason: "Valid", Message: "spec is valid", LastTransitionTime: time.Now().UTC(),
			}
			seed := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status: &api.DeviceStatus{
					Conditions:           []api.Condition{specValid},
					EnrollmentCredential: &api.DeviceEnrollmentCredentialStatus{Revoked: true},
				},
			}
			_, err := devStore.Create(ctx, orgId, &seed, nil)
			Expect(err).ToNot(HaveOccurred())

			hooksCondition := api.Condition{
				Type: api.ConditionTypeDeviceEnrollmentHooks, Status: api.ConditionStatusFalse,
				Reason: "Failed", Message: "hook failed", LastTransitionTime: time.Now().UTC(),
			}
			version := int64(1)
			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			update.Status.AgentStatusVersion = &version
			update.Status.Conditions = []api.Condition{{
				Type: api.ConditionTypeDeviceUpdating, Status: api.ConditionStatusFalse,
				Reason: "Idle", Message: "not updating", LastTransitionTime: time.Now().UTC(),
			}}
			_, _, err = devStore.UpdateStatus(ctx, orgId, &update, nil, devicestore.WithServiceConditions(func(current *api.Device, status *api.DeviceStatus) ([]api.Condition, error) {
				Expect(status).ToNot(BeNil())
				return []api.Condition{specValid, hooksCondition}, nil
			}))
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.AgentStatusVersion).To(Equal(&version))
			Expect(got.Status.EnrollmentCredential).ToNot(BeNil())
			Expect(got.Status.EnrollmentCredential.Revoked).To(BeTrue())
			Expect(api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceSpecValid)).ToNot(BeNil())
			foundHooks := api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceEnrollmentHooks)
			Expect(foundHooks).ToNot(BeNil())
			Expect(foundHooks.Reason).To(Equal("Failed"))
			Expect(api.FindStatusCondition(got.Status.Conditions, api.ConditionTypeDeviceUpdating)).ToNot(BeNil())
		})

		It("When service conditions are unchanged it should not rewrite the service conditions column", func() {
			name := "status-service-conditions-unchanged"
			specValid := api.Condition{
				Type: api.ConditionTypeDeviceSpecValid, Status: api.ConditionStatusTrue,
				Reason: "Valid", Message: "spec is valid", LastTransitionTime: time.Now().UTC(),
			}
			seed := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status: &api.DeviceStatus{
					Conditions: []api.Condition{specValid},
				},
			}
			_, err := devStore.Create(ctx, orgId, &seed, nil)
			Expect(err).ToNot(HaveOccurred())

			version := int64(1)
			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			update.Status.AgentStatusVersion = &version

			recorder := &labelSyncQueryRecorder{Interface: db.Logger}
			observedDB := db.Session(&gorm.Session{Context: ctx, Logger: recorder})
			observedStore := devicestore.NewDeviceStore(observedDB, log.WithField("pkg", "device-store"))
			_, _, err = observedStore.UpdateStatus(ctx, orgId, &update, nil, devicestore.WithServiceConditions(
				func(*api.Device, *api.DeviceStatus) ([]api.Condition, error) {
					return []api.Condition{specValid}, nil
				},
			))
			Expect(err).ToNot(HaveOccurred())

			updates := 0
			for _, query := range recorder.drain() {
				if !strings.Contains(query, `UPDATE "devices"`) {
					continue
				}
				updates++
				Expect(query).NotTo(ContainSubstring(`"service_conditions"=jsonb_set`))
			}
			Expect(updates).To(Equal(1))
		})

		It("When UpdateStatus stores application delta outcomes it should return them on Get", func() {
			name := "os-delta-status-fields"
			testutil.CreateTestDevice(ctx, devStore, orgId, name, nil, nil, nil)
			status := api.NewDeviceStatus()
			outcome := api.DeviceDeltaApplyOutcomeApplied
			status.Os.LastDelta = &api.DeviceDeltaApplyStatus{
				FallbackReason: lo.ToPtr("delta apply failed"),
				Outcome:        api.DeviceDeltaApplyOutcomeFallback,
			}
			status.Applications = []api.DeviceApplicationStatus{
				{
					Name:      "app",
					Ready:     "1/1",
					Restarts:  0,
					Status:    api.ApplicationStatusRunning,
					Embedded:  false,
					AppType:   api.AppTypeContainer,
					LastDelta: &api.DeviceDeltaApplyStatus{Outcome: outcome},
				},
				{
					Name:      "unchanged-app",
					Ready:     "1/1",
					Restarts:  0,
					Status:    api.ApplicationStatusRunning,
					Embedded:  false,
					AppType:   api.AppTypeContainer,
					LastDelta: &api.DeviceDeltaApplyStatus{Outcome: api.DeviceDeltaApplyOutcomeNotRequired},
				},
			}
			device := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   &status,
			}
			_, _, err := devStore.UpdateStatus(ctx, orgId, &device, nil)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status).ToNot(BeNil())
			Expect(got.Status.Os.LastDelta).ToNot(BeNil())
			Expect(got.Status.Os.LastDelta.FallbackReason).ToNot(BeNil())
			Expect(*got.Status.Os.LastDelta.FallbackReason).To(Equal("delta apply failed"))
			Expect(got.Status.Applications).To(HaveLen(2))
			Expect(got.Status.Applications[0].LastDelta).ToNot(BeNil())
			Expect(got.Status.Applications[0].LastDelta.Outcome).To(Equal(api.DeviceDeltaApplyOutcomeApplied))
			Expect(got.Status.Applications[1].LastDelta).ToNot(BeNil())
			Expect(got.Status.Applications[1].LastDelta.Outcome).To(Equal(api.DeviceDeltaApplyOutcomeNotRequired))
		})

		It("When agent reports delta outcomes it should preserve control plane delta size estimates", func() {
			name := "delta-size-estimate-merge"
			device := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{
					Image: "quay.io/acme/os:v2",
				}},
				Status: lo.ToPtr(api.NewDeviceStatus()),
			}
			rendered := &devicestore.DeviceRendered{
				OsImage: "quay.io/acme/os:v2",
				DeltaEstimates: &devicestore.DeviceDeltaEstimates{
					OSDeltaSize: lo.ToPtr("45 MiB"),
					ApplicationDeltaSizes: map[string]*string{
						"app": lo.ToPtr("12 MiB"),
					},
				},
			}
			_, err := devStore.Create(ctx, orgId, &device, rendered)
			Expect(err).ToNot(HaveOccurred())

			reported := api.NewDeviceStatus()
			reported.Os.LastDelta = &api.DeviceDeltaApplyStatus{Outcome: api.DeviceDeltaApplyOutcomeApplied}
			reported.Applications = []api.DeviceApplicationStatus{{
				Name:      "app",
				Ready:     "1/1",
				Restarts:  0,
				Status:    api.ApplicationStatusRunning,
				Embedded:  false,
				AppType:   api.AppTypeContainer,
				LastDelta: &api.DeviceDeltaApplyStatus{Outcome: api.DeviceDeltaApplyOutcomeApplied},
			}}
			update := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Status:   &reported,
			}
			updated, _, err := devStore.UpdateStatus(ctx, orgId, &update, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Status.Os.DeltaSize).To(Equal(lo.ToPtr("45 MiB")))
			Expect(updated.Status.Os.LastDelta.Outcome).To(Equal(api.DeviceDeltaApplyOutcomeApplied))
			Expect(updated.Status.Applications).To(HaveLen(1))
			Expect(updated.Status.Applications[0].DeltaSize).To(Equal(lo.ToPtr("12 MiB")))
			Expect(updated.Status.Applications[0].LastDelta.Outcome).To(Equal(api.DeviceDeltaApplyOutcomeApplied))

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.Os.DeltaSize).To(Equal(lo.ToPtr("45 MiB")))
			Expect(got.Status.Applications[0].DeltaSize).To(Equal(lo.ToPtr("12 MiB")))
		})

		It("When a non-render update omits delta estimates it should preserve stored estimates", func() {
			name := "delta-size-preserved-on-update"
			device := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Spec: &api.DeviceSpec{Os: &api.DeviceOsSpec{
					Image: "quay.io/acme/os:v2",
				}},
				Status: lo.ToPtr(api.NewDeviceStatus()),
			}
			device.Status.Applications = []api.DeviceApplicationStatus{{
				Name:    "app",
				AppType: api.AppTypeContainer,
			}}
			rendered := &devicestore.DeviceRendered{
				OsImage: "quay.io/acme/os:v2",
				DeltaEstimates: &devicestore.DeviceDeltaEstimates{
					OSDeltaSize: lo.ToPtr("45 MiB"),
					ApplicationDeltaSizes: map[string]*string{
						"app": lo.ToPtr("12 MiB"),
					},
				},
			}
			_, err := devStore.Create(ctx, orgId, &device, rendered)
			Expect(err).ToNot(HaveOccurred())

			_, _, _, err = devStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				m.Device.Metadata.Owner = lo.ToPtr("metadata-update")
				m.Device.Status.Os.DeltaSize = nil
				for i := range m.Device.Status.Applications {
					m.Device.Status.Applications[i].DeltaSize = nil
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Status.Os.DeltaSize).To(Equal(lo.ToPtr("45 MiB")))
			Expect(got.Status.Applications).To(HaveLen(1))
			Expect(got.Status.Applications[0].DeltaSize).To(Equal(lo.ToPtr("12 MiB")))
		})

		It("When a rendered OS deltaImage is set it should appear only in the rendered spec", func() {
			name := "delta-image-set"
			image := "quay.io/acme/os:latest"
			deltaRef := "quay.io/acme/os@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
			device := api.Device{
				Metadata: api.ObjectMeta{
					Name:        lo.ToPtr(name),
					Annotations: &map[string]string{api.DeviceAnnotationRenderedVersion: "1"},
				},
				Spec:   &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: image}},
				Status: lo.ToPtr(api.NewDeviceStatus()),
			}
			rendered := &devicestore.DeviceRendered{
				OsImage:    image,
				DeltaImage: lo.ToPtr(deltaRef),
			}
			_, err := devStore.Create(ctx, orgId, &device, rendered)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Spec).ToNot(BeNil())
			Expect(got.Spec.Os).ToNot(BeNil())
			Expect(got.Spec.Os.DeltaImage).To(BeNil())

			renderedGot, err := devStore.GetRendered(ctx, orgId, name, nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedGot.Spec.Os.DeltaImage).To(Equal(lo.ToPtr(deltaRef)))
		})

		It("When spec Os.DeltaImage is omitted it should leave DeltaImage nil on Get", func() {
			name := "delta-image-omitted"
			device := api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
				Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "quay.io/acme/os:latest"}},
				Status:   lo.ToPtr(api.NewDeviceStatus()),
			}
			_, err := devStore.Create(ctx, orgId, &device, nil)
			Expect(err).ToNot(HaveOccurred())

			got, err := devStore.Get(ctx, orgId, name)
			Expect(err).ToNot(HaveOccurred())
			Expect(got.Spec).ToNot(BeNil())
			Expect(got.Spec.Os).ToNot(BeNil())
			Expect(got.Spec.Os.DeltaImage).To(BeNil())
		})

		It("Delete device success", func() {
			deleted, err := devStore.Delete(ctx, orgId, "mydevice-1", callback)
			Expect(err).ToNot(HaveOccurred())
			Expect(deleted).NotTo(Equal(uuid.Nil))
			Expect(called).To(BeTrue())
		})

		It("Delete device success when not found", func() {
			deleted, err := devStore.Delete(ctx, orgId, "nonexistent", callback)
			Expect(err).ToNot(HaveOccurred())
			Expect(deleted).To(Equal(uuid.Nil))
			Expect(called).To(BeFalse())
		})

		It("When deleting notify secrets fails it should roll back device deletion", func() {
			const callbackName = "test:fail-notify-secret-delete"
			Expect(db.Callback().Delete().Before("gorm:delete").Register(callbackName, func(tx *gorm.DB) {
				if _, ok := tx.Statement.Model.(*model.EnrollmentHookNotifySecret); ok {
					_ = tx.AddError(errors.New("notify secret delete failed"))
				}
			})).To(Succeed())
			DeferCleanup(func() {
				Expect(db.Callback().Delete().Remove(callbackName)).To(Succeed())
			})

			deleted, err := devStore.Delete(ctx, orgId, "mydevice-1", callback)
			Expect(err).To(HaveOccurred())
			Expect(deleted).To(Equal(uuid.Nil))
			Expect(called).To(BeFalse())

			_, err = devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
		})

		It("List with summary", func() {
			allDevices, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(allDevices.Items).To(HaveLen(3))
			expectedApplicationMap := make(map[string]int64)
			expectedSummaryMap := make(map[string]int64)
			expectedUpdatedMap := make(map[string]int64)
			expectedOsModeMap := make(map[string]int64)
			for i := range allDevices.Items {
				d := &allDevices.Items[i]
				applicationStatus := fmt.Sprintf("application-%d", i)
				d.Status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusType(applicationStatus)
				expectedApplicationMap[applicationStatus] = expectedApplicationMap[applicationStatus] + 1
				status := lo.Ternary(i%2 == 0, "status-1", "status-2")
				expectedSummaryMap[status] = expectedSummaryMap[status] + 1
				d.Status.Summary.Status = api.DeviceSummaryStatusType(status)
				updatedStatus := fmt.Sprintf("updated-%d", i)
				d.Status.Updated.Status = api.DeviceUpdatedStatusType(updatedStatus)
				expectedUpdatedMap[updatedStatus] = expectedUpdatedMap[updatedStatus] + 1
				switch i {
				case 0:
					d.Status.Capabilities = &api.DeviceCapabilities{OsMode: lo.ToPtr(api.OsModeImage)}
					expectedOsModeMap[string(api.OsModeImage)]++
				case 1:
					d.Status.Capabilities = &api.DeviceCapabilities{OsMode: lo.ToPtr(api.OsModePackage)}
					expectedOsModeMap[string(api.OsModePackage)]++
				default:
					d.Status.Capabilities = nil
					expectedOsModeMap[model.CapabilityCountUnknown]++
				}
				_, _, err = devStore.UpdateStatus(ctx, orgId, d, nil)
				Expect(err).ToNot(HaveOccurred())
			}
			allDevices, err = devStore.List(ctx, orgId, devicestore.DeviceListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(allDevices.Items).To(HaveLen(3))
			Expect(allDevices.Summary.ApplicationStatus).To(Equal(expectedApplicationMap))
			Expect(allDevices.Summary.SummaryStatus).To(Equal(expectedSummaryMap))
			Expect(allDevices.Summary.UpdateStatus).To(Equal(expectedUpdatedMap))
			Expect(allDevices.Summary.Capabilities).ToNot(BeNil())
			Expect(allDevices.Summary.Capabilities.OsMode).ToNot(BeNil())
			Expect(*allDevices.Summary.Capabilities.OsMode).To(Equal(expectedOsModeMap))
			Expect(allDevices.Summary.Total).To(Equal(int64(3)))

			allDevicesSummary, err := devStore.Summary(ctx, orgId, store.ListParams{})
			Expect(err).ToNot(HaveOccurred())
			Expect(allDevicesSummary.ApplicationStatus).To(Equal(expectedApplicationMap))
			Expect(allDevicesSummary.SummaryStatus).To(Equal(expectedSummaryMap))
			Expect(allDevicesSummary.UpdateStatus).To(Equal(expectedUpdatedMap))
			Expect(allDevicesSummary.Capabilities).ToNot(BeNil())
			Expect(allDevicesSummary.Capabilities.OsMode).ToNot(BeNil())
			Expect(*allDevicesSummary.Capabilities.OsMode).To(Equal(expectedOsModeMap))
			Expect(allDevicesSummary.Total).To(Equal(int64(3)))
		})

		It("List with paging", func() {
			listParams := devicestore.DeviceListParams{ListParams: store.ListParams{Limit: 1000}}
			allDevices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(allDevices.Items).To(HaveLen(numDevices))
			allDevNames := make([]string, len(allDevices.Items))
			for i, dev := range allDevices.Items {
				allDevNames[i] = *dev.Metadata.Name
			}

			foundDevNames := make([]string, len(allDevices.Items))
			listParams.Limit = 1
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(*devices.Metadata.RemainingItemCount).To(Equal(int64(2)))
			foundDevNames[0] = *devices.Items[0].Metadata.Name

			cont, err := store.ParseContinueString(devices.Metadata.Continue)
			Expect(err).ToNot(HaveOccurred())
			listParams.Continue = cont
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(*devices.Metadata.RemainingItemCount).To(Equal(int64(1)))
			foundDevNames[1] = *devices.Items[0].Metadata.Name

			cont, err = store.ParseContinueString(devices.Metadata.Continue)
			Expect(err).ToNot(HaveOccurred())
			listParams.Continue = cont
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(devices.Metadata.RemainingItemCount).To(BeNil())
			Expect(devices.Metadata.Continue).To(BeNil())
			foundDevNames[2] = *devices.Items[0].Metadata.Name

			for i := range allDevNames {
				Expect(allDevNames[i]).To(Equal(foundDevNames[i]))
			}
		})

		It("List with paging", func() {
			listParams := devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					LabelSelector: selector.NewLabelSelectorFromMapOrDie(map[string]string{"key": "value-1"}),
				},
			}
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(*devices.Items[0].Metadata.Name).To(Equal("mydevice-1"))
		})

		It("List with status field filter paging", func() {
			listParams := devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.updated.status in (Unknown, Updating)", selector.WithPrivateSelectors()),
				},
			}
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(3))
		})

		It("When selecting update stages it should filter the full tenant list before paging", func() {
			for _, tc := range updateStageCases {
				testutil.CreateTestDevice(ctx, devStore, orgId, tc.name, nil, nil, nil)
				device, err := devStore.Get(ctx, orgId, tc.name)
				Expect(err).ToNot(HaveOccurred())
				device.Status.Updated.Status = tc.updated
				device.Status.Summary.Status = tc.summary
				device.Status.SystemInfo.AgentVersion = tc.version
				switch tc.name {
				case "stage-04-rebooting", "stage-08-rc-reboot", "stage-08-unknown-reboot", "stage-12-valid-build-reboot", "stage-18-disconnected-reboot":
					device.Status.SystemInfo.RebootDirectionSupported = new(true)
				case "stage-17-leading-zero-reboot":
					device.Status.SystemInfo.RebootDirectionSupported = new(false)
				}
				device.Status.Conditions = []api.Condition{{
					Type: api.ConditionTypeDeviceUpdating, Status: tc.conditionStatus, Reason: tc.reason,
				}}
				_, _, err = devStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())
				seen := time.Now().UTC()
				if tc.name == "stage-09-disconnected" || tc.name == "stage-18-disconnected-reboot" {
					seen = seen.Add(-api.DeviceDisconnectedTimeout - time.Minute)
				}
				setLastSeen(db, orgId, tc.name, seen)
			}
			for _, check := range updateStageChecks {
				devices, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{UpdateStages: []string{check.stage}})
				Expect(err).ToNot(HaveOccurred())
				names := make([]string, 0, len(devices.Items))
				for _, device := range devices.Items {
					names = append(names, lo.FromPtr(device.Metadata.Name))
				}
				Expect(names).To(ConsistOf(check.want))
			}

			unavailable, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{UpdateStages: []string{"Unavailable"}})
			Expect(err).ToNot(HaveOccurred())
			unavailableNames := make([]string, 0, len(unavailable.Items))
			for _, device := range unavailable.Items {
				unavailableNames = append(unavailableNames, lo.FromPtr(device.Metadata.Name))
			}
			Expect(unavailableNames).To(ConsistOf(
				"stage-07-old-reboot", "stage-11-false-condition", "stage-13-invalid-build-reboot",
				"stage-14-unavailable-reason", "stage-16-beta-reboot",
				"stage-17-leading-zero-reboot",
			))

			union, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{UpdateStages: []string{"Staged", "Unavailable"}})
			Expect(err).ToNot(HaveOccurred())
			unionNames := make([]string, 0, len(union.Items))
			for _, device := range union.Items {
				unionNames = append(unionNames, lo.FromPtr(device.Metadata.Name))
			}
			Expect(unionNames).To(ConsistOf(
				"stage-02-staged", "stage-06-staged", "stage-07-old-reboot",
				"stage-11-false-condition", "stage-13-invalid-build-reboot", "stage-14-unavailable-reason",
				"stage-16-beta-reboot", "stage-17-leading-zero-reboot",
			))

			params := devicestore.DeviceListParams{ListParams: store.ListParams{Limit: 1}, UpdateStages: []string{"Staged"}}
			first, err := devStore.List(ctx, orgId, params)
			Expect(err).ToNot(HaveOccurred())
			Expect(first.Items).To(HaveLen(1))
			Expect(lo.FromPtr(first.Items[0].Metadata.Name)).To(Equal("stage-02-staged"))
			Expect(first.Metadata.Continue).ToNot(BeNil())
			params.Continue, err = store.ParseContinueString(first.Metadata.Continue)
			Expect(err).ToNot(HaveOccurred())
			second, err := devStore.List(ctx, orgId, params)
			Expect(err).ToNot(HaveOccurred())
			Expect(second.Items).To(HaveLen(1))
			Expect(lo.FromPtr(second.Items[0].Metadata.Name)).To(Equal("stage-06-staged"))
			Expect(second.Metadata.Continue).To(BeNil())

			coarse, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{ListParams: store.ListParams{
				FieldSelector: selector.NewFieldSelectorOrDie("status.updated.status=Updating"),
			}})
			Expect(err).ToNot(HaveOccurred())
			coarseNames := make([]string, 0, len(coarse.Items))
			for _, device := range coarse.Items {
				coarseNames = append(coarseNames, lo.FromPtr(device.Metadata.Name))
			}
			Expect(coarseNames).To(ContainElements("stage-01-downloading", "stage-02-staged", "stage-03-applying", "stage-04-rebooting", "stage-05-rollback-reboot"))

			otherOrg := uuid.New()
			Expect(testutil.CreateTestOrganization(ctx, organizationStore, otherOrg)).To(Succeed())
			testutil.CreateTestDevice(ctx, devStore, otherOrg, "other-tenant-staged", nil, nil, nil)
			otherDevice, err := devStore.Get(ctx, otherOrg, "other-tenant-staged")
			Expect(err).ToNot(HaveOccurred())
			otherDevice.Status.Updated.Status = api.DeviceUpdatedStatusUpdating
			otherDevice.Status.Conditions = []api.Condition{{
				Type: api.ConditionTypeDeviceUpdating, Status: api.ConditionStatusTrue, Reason: "ReadyToUpdate",
			}}
			_, _, err = devStore.UpdateStatus(ctx, otherOrg, otherDevice, nil)
			Expect(err).ToNot(HaveOccurred())
			setLastSeen(db, otherOrg, "other-tenant-staged", time.Now().UTC())
			tenantResult, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{UpdateStages: []string{"Staged"}})
			Expect(err).ToNot(HaveOccurred())
			Expect(tenantResult.Items).To(HaveLen(2))
		})

		It("List with status.capabilities.osMode field filter", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "osmode-package", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "osmode-image", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "osmode-absent", nil, nil, nil)

			setOsMode := func(name string, mode *api.OsModeType) {
				status := api.NewDeviceStatus()
				if mode != nil {
					status.Capabilities = &api.DeviceCapabilities{OsMode: mode}
				}
				device := api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Status:   &status,
				}
				_, _, err := devStore.UpdateStatus(ctx, orgId, &device, nil)
				Expect(err).ToNot(HaveOccurred())
			}

			setOsMode("osmode-package", lo.ToPtr(api.OsModePackage))
			setOsMode("osmode-image", lo.ToPtr(api.OsModeImage))
			setOsMode("osmode-absent", nil)

			deviceNames := func(items []api.Device) []string {
				names := make([]string, 0, len(items))
				for _, d := range items {
					names = append(names, *d.Metadata.Name)
				}
				return names
			}

			packageList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.capabilities.osMode=package", selector.WithPrivateSelectors()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(packageList.Items)).To(ConsistOf("osmode-package"))

			imageList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.capabilities.osMode=image", selector.WithPrivateSelectors()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(imageList.Items)).To(ConsistOf("osmode-image"))
		})

		It("List with status.systemInfo.osMode field filter", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "sysinfo-osmode-package", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "sysinfo-osmode-image", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "sysinfo-osmode-absent", nil, nil, nil)

			setSystemInfoOsMode := func(name string, mode *api.OsModeType) {
				device, err := devStore.Get(ctx, orgId, name)
				Expect(err).ToNot(HaveOccurred())
				device.Status.SystemInfo.OsMode = mode
				_, _, err = devStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())
			}

			setSystemInfoOsMode("sysinfo-osmode-package", lo.ToPtr(api.OsModePackage))
			setSystemInfoOsMode("sysinfo-osmode-image", lo.ToPtr(api.OsModeImage))
			setSystemInfoOsMode("sysinfo-osmode-absent", nil)

			deviceNames := func(items []api.Device) []string {
				names := make([]string, 0, len(items))
				for _, d := range items {
					names = append(names, *d.Metadata.Name)
				}
				return names
			}

			packageList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.systemInfo.osMode=package", selector.WithPrivateSelectors()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(packageList.Items)).To(ConsistOf("sysinfo-osmode-package"))

			imageList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.systemInfo.osMode=image", selector.WithPrivateSelectors()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(imageList.Items)).To(ConsistOf("sysinfo-osmode-image"))
		})

		It("List with status.systemInfo.deltaEligible field filter", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "delta-eligible", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "delta-ineligible", nil, nil, nil)

			setDeltaEligible := func(name string, eligible bool) {
				device, err := devStore.Get(ctx, orgId, name)
				Expect(err).ToNot(HaveOccurred())
				device.Status.SystemInfo.DeltaEligible = lo.ToPtr(eligible)
				_, _, err = devStore.UpdateStatus(ctx, orgId, device, nil)
				Expect(err).ToNot(HaveOccurred())
			}

			setDeltaEligible("delta-eligible", true)
			setDeltaEligible("delta-ineligible", false)

			devices, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.systemInfo.deltaEligible=true", selector.WithPrivateSelectors()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(devices.Items).To(HaveLen(1))
			Expect(*devices.Items[0].Metadata.Name).To(Equal("delta-eligible"))
		})

		It("When filtering by enrollment credential fields it should return the expected devices", func() {
			erStore := enrollmentrequeststore.NewEnrollmentRequestStore(db, log.WithField("pkg", "enrollmentrequest-store"))
			createProjectedDevice := func(name, certificateName string, revoked bool) {
				status := api.NewDeviceStatus()
				status.EnrollmentCredential = &api.DeviceEnrollmentCredentialStatus{
					Revoked: revoked,
				}
				_, err := devStore.Create(ctx, orgId, &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Status:   &status,
				}, nil)
				Expect(err).ToNot(HaveOccurred())
				_, err = erStore.Create(ctx, orgId, &api.EnrollmentRequest{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Spec:     api.EnrollmentRequestSpec{Csr: "csr"},
					Status:   &api.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr(certificateName), EnrollmentCertificateUid: lo.ToPtr(credentialUID(certificateName).String())},
				})
				Expect(err).ToNot(HaveOccurred())
			}
			createProjectedDevice("credential-a-revoked", "credential-a", true)
			createProjectedDevice("credential-a-active", "credential-a", false)
			createProjectedDevice("credential-b-active", "credential-b", false)

			deviceNames := func(items []api.Device) []string {
				names := make([]string, 0, len(items))
				for _, device := range items {
					names = append(names, *device.Metadata.Name)
				}
				return names
			}

			credentialList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCertificateName=credential-a"),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(credentialList.Items)).To(ConsistOf("credential-a-revoked", "credential-a-active"))

			credentialList, err = devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("enrollmentCertificateUid=" + credentialUID("credential-b").String()),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(credentialList.Items)).To(ConsistOf("credential-b-active"))

			revocationList, err := devStore.List(ctx, orgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("status.enrollmentCredential.revoked=true"),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNames(revocationList.Items)).To(ConsistOf("credential-a-revoked"))

			Expect(db.Migrator().HasIndex(&model.Device{}, "idx_devices_enrollment_credential_revoked")).To(BeTrue())
			Expect(db.Migrator().HasIndex(&model.EnrollmentRequest{}, "idx_enrollment_requests_enrollment_certificate_name")).To(BeTrue())
		})

		It("When revoking an enrollment credential it should flag all matching devices in bounded batches", func() {
			erStore := enrollmentrequeststore.NewEnrollmentRequestStore(db, log.WithField("pkg", "enrollmentrequest-store"))
			createDevice := func(name, credentialName string, revoked bool, conditions []api.Condition) {
				status := api.NewDeviceStatus()
				status.Conditions = conditions
				status.EnrollmentCredential = &api.DeviceEnrollmentCredentialStatus{
					Revoked: revoked,
				}
				_, err := devStore.Create(ctx, orgId, &api.Device{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Status:   &status,
				}, nil)
				Expect(err).ToNot(HaveOccurred())
				_, err = erStore.Create(ctx, orgId, &api.EnrollmentRequest{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
					Spec:     api.EnrollmentRequestSpec{Csr: "csr"},
					Status:   &api.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr(credentialName), EnrollmentCertificateUid: lo.ToPtr(credentialUID(credentialName).String())},
				})
				Expect(err).ToNot(HaveOccurred())
			}
			existingCondition := api.Condition{
				Type:               api.ConditionTypeDeviceSpecValid,
				Status:             api.ConditionStatusTrue,
				Reason:             "Valid",
				Message:            "valid",
				LastTransitionTime: time.Now().UTC(),
			}
			createDevice("credential-a-one", "credential-a", false, []api.Condition{existingCondition})
			createDevice("credential-a-two", "credential-a", false, nil)
			createDevice("credential-b-one", "credential-b", false, nil)
			_, err := devStore.Create(ctx, orgId, &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr("credential-a-legacy")},
				Status:   &api.DeviceStatus{Conditions: []api.Condition{}},
			}, nil)
			Expect(err).ToNot(HaveOccurred())
			_, err = erStore.Create(ctx, orgId, &api.EnrollmentRequest{
				Metadata: api.ObjectMeta{Name: lo.ToPtr("credential-a-legacy")},
				Spec:     api.EnrollmentRequestSpec{Csr: "csr"},
				Status:   &api.EnrollmentRequestStatus{EnrollmentCertificateName: lo.ToPtr("credential-a"), EnrollmentCertificateUid: lo.ToPtr(credentialUID("credential-a").String())},
			})
			Expect(err).ToNot(HaveOccurred())

			count, err := devStore.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credentialUID("credential-a"), 1)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(int64(1)))

			count, err = devStore.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credentialUID("credential-a"), 1000)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(int64(2)))

			for _, name := range []string{"credential-a-one", "credential-a-two", "credential-a-legacy"} {
				device, err := devStore.Get(ctx, orgId, name)
				Expect(err).ToNot(HaveOccurred())
				Expect(device.Status.EnrollmentCredential).ToNot(BeNil())
				Expect(device.Status.EnrollmentCredential.Revoked).To(BeTrue())
				condition := api.FindStatusCondition(device.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)
				Expect(condition).ToNot(BeNil())
				Expect(condition.Status).To(Equal(api.ConditionStatusTrue))
				Expect(condition.Reason).To(Equal(api.EnrollmentCredentialRevokedReason))
			}

			deviceA, err := devStore.Get(ctx, orgId, "credential-a-one")
			Expect(err).ToNot(HaveOccurred())
			Expect(api.FindStatusCondition(deviceA.Status.Conditions, api.ConditionTypeDeviceSpecValid)).ToNot(BeNil())

			deviceB, err := devStore.Get(ctx, orgId, "credential-b-one")
			Expect(err).ToNot(HaveOccurred())
			Expect(deviceB.Status.EnrollmentCredential.Revoked).To(BeFalse())
			Expect(api.FindStatusCondition(deviceB.Status.Conditions, api.ConditionTypeDeviceEnrollmentCredentialRevoked)).To(BeNil())

			count, err = devStore.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credentialUID("credential-a"), 1000)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(BeZero())
		})

		It("List with owner selector", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "fleet-a-device", lo.ToPtr("Fleet/fleet-a"), nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "fleet-b-device", lo.ToPtr("Fleet/fleet-b"), nil, nil)
			listParams := devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit: 1000,
					FieldSelector: selector.NewFieldSelectorFromMapOrDie(
						map[string]string{"metadata.owner": "Fleet/fleet-a"}, selector.WithPrivateSelectors()),
				},
			}
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))

			listParams = devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit: 1000,
					FieldSelector: selector.NewFieldSelectorFromMapOrDie(
						map[string]string{"metadata.owner": "Fleet/fleet-b"}, selector.WithPrivateSelectors()),
				},
			}
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))

			listParams = devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: selector.NewFieldSelectorOrDie("metadata.owner in (Fleet/fleet-a, Fleet/fleet-b)", selector.WithPrivateSelectors()),
				},
			}
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(2))
		})

		It("List with CVE ID filter", func() {
			findingStore := vulnerabilityfindingstore.NewVulnerabilityFindingStore(db, log.WithField("pkg", "vulnerabilityfinding-store"))

			// Create devices with OS image digests
			testutil.CreateTestDevice(ctx, devStore, orgId, "device-with-cve", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "device-without-cve", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "device-no-digest", nil, nil, nil)

			// Set OS digests for two devices
			digest1 := "sha256:aaaa1111"
			digest2 := "sha256:bbbb2222"
			setDeviceOsDigest(ctx, devStore, orgId, "device-with-cve", digest1)
			setDeviceOsDigest(ctx, devStore, orgId, "device-without-cve", digest2)

			// Create vulnerability findings - only digest1 has CVE-2024-1234
			findings := []model.VulnerabilityFinding{
				{
					ImageDigest: digest1,
					CveID:       "CVE-2024-1234",
					Status:      model.VulnerabilityStatusAffected,
					Severity:    model.VulnerabilitySeverityCritical,
				},
				{
					ImageDigest: digest1,
					CveID:       "CVE-2024-5678",
					Status:      model.VulnerabilityStatusAffected,
					Severity:    model.VulnerabilitySeverityHigh,
				},
				{
					ImageDigest: digest2,
					CveID:       "CVE-2024-9999",
					Status:      model.VulnerabilityStatusAffected,
					Severity:    model.VulnerabilitySeverityMedium,
				},
			}
			_, err := findingStore.UpsertFindings(ctx, findings)
			Expect(err).ToNot(HaveOccurred())

			// List without CVE filter - should return all devices with spec
			listParams := devicestore.DeviceListParams{ListParams: store.ListParams{Limit: 1000}}
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(BeNumerically(">=", 3))

			// List with CVE filter for CVE-2024-1234 - should return only device-with-cve
			cveID := "CVE-2024-1234"
			listParams = devicestore.DeviceListParams{
				ListParams: store.ListParams{Limit: 1000},
				CveID:      &cveID,
			}
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(*devices.Items[0].Metadata.Name).To(Equal("device-with-cve"))

			// List with CVE filter for CVE-2024-9999 - should return only device-without-cve
			cveID = "CVE-2024-9999"
			listParams = devicestore.DeviceListParams{
				ListParams: store.ListParams{Limit: 1000},
				CveID:      &cveID,
			}
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(1))
			Expect(*devices.Items[0].Metadata.Name).To(Equal("device-without-cve"))

			// List with CVE filter for non-existent CVE - should return empty
			cveID = "CVE-9999-9999"
			listParams = devicestore.DeviceListParams{
				ListParams: store.ListParams{Limit: 1000},
				CveID:      &cveID,
			}
			devices, err = devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(len(devices.Items)).To(Equal(0))
		})

		It("List with CVE ID and device status lifecycle field selector (no ambiguous SQL status column)", func() {
			findingStore := vulnerabilityfindingstore.NewVulnerabilityFindingStore(db, log.WithField("pkg", "vulnerabilityfinding-store"))
			digest := "sha256:cve-fs-digest"

			testutil.CreateTestDevice(ctx, devStore, orgId, "device-cve-fs-enrolled", nil, nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "device-cve-fs-not-enrolled", nil, nil, nil)

			setDeviceOsDigest(ctx, devStore, orgId, "device-cve-fs-enrolled", digest)
			setDeviceOsDigest(ctx, devStore, orgId, "device-cve-fs-not-enrolled", digest)

			enrolled, err := devStore.Get(ctx, orgId, "device-cve-fs-enrolled")
			Expect(err).ToNot(HaveOccurred())
			enrolled.Status.Lifecycle.Status = api.DeviceLifecycleStatusEnrolled
			_, _, err = devStore.UpdateStatus(ctx, orgId, enrolled, nil)
			Expect(err).ToNot(HaveOccurred())

			notEnrolledDev, err := devStore.Get(ctx, orgId, "device-cve-fs-not-enrolled")
			Expect(err).ToNot(HaveOccurred())
			Expect(notEnrolledDev.Status.Lifecycle.Status).ToNot(Equal(api.DeviceLifecycleStatusEnrolled))

			cveForTest := "CVE-2099-9901"
			_, err = findingStore.UpsertFindings(ctx, []model.VulnerabilityFinding{
				{
					ImageDigest: digest,
					CveID:       cveForTest,
					Status:      model.VulnerabilityStatusAffected,
					Severity:    model.VulnerabilitySeverityHigh,
				},
			})
			Expect(err).ToNot(HaveOccurred())

			fs, err := selector.NewFieldSelector("status.lifecycle.status in (Enrolled)", selector.WithPrivateSelectors())
			Expect(err).ToNot(HaveOccurred())

			cveID := cveForTest
			listParams := devicestore.DeviceListParams{
				ListParams: store.ListParams{
					Limit:         1000,
					FieldSelector: fs,
				},
				CveID: &cveID,
			}
			devices, err := devStore.List(ctx, orgId, listParams)
			Expect(err).ToNot(HaveOccurred())
			Expect(devices.Items).To(HaveLen(1))
			Expect(*devices.Items[0].Metadata.Name).To(Equal("device-cve-fs-enrolled"))
		})

		It("Mutate device create mode", func() {
			imageName := "tv"
			device := api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr("newresourcename"),
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: imageName},
				},
				Status: nil,
			}
			dev, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, dev, created, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(Equal(true))
			Expect(dev.ApiVersion).To(Equal(model.DeviceAPIVersion()))
			Expect(dev.Kind).To(Equal(api.DeviceKind))
			Expect(dev.Spec.Os.Image).To(Equal(imageName))
		})

		It("Mutate device update mode", func() {
			status := api.NewDeviceStatus()
			device := api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr("mydevice-1"),
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{
						Image: "newos",
					},
				},
				Status: &status,
			}
			dev, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, dev, created, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(Equal(false))
			Expect(dev.ApiVersion).To(Equal(model.DeviceAPIVersion()))
			Expect(dev.Kind).To(Equal(api.DeviceKind))
			Expect(dev.Spec.Os.Image).To(Equal("newos"))
		})

		It("Mutate update owned from API succeeds at store layer", func() {
			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			dev.Metadata.Owner = lo.ToPtr("newowner")
			dev.Spec.Os.Image = "oldos"
			dev, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, dev)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, dev, false, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(called).To(BeTrue())

			dev.Spec.Os.Image = "newos"
			updated, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, dev)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, updated, false, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Spec.Os.Image).To(Equal("newos"))
		})

		It("Mutate update labels owned from API", func() {
			// Create a comprehensive DeviceSpec with all possible fields to test our comparison logic
			createComprehensiveTestDevice := func(orgId uuid.UUID, name string, owner *string, labels *map[string]string) api.Device {
				// Create OS spec
				osSpec := &api.DeviceOsSpec{
					Image: "quay.io/flightctl/comprehensive-os:latest",
				}

				// Create all types of config providers (union types)
				gitConfig := &api.GitConfigProviderSpec{
					Name: "git-config",
					GitRef: struct {
						Path           string `json:"path"`
						Repository     string `json:"repository"`
						TargetRevision string `json:"targetRevision"`
					}{
						Path:           "/config/git",
						Repository:     "test-repo",
						TargetRevision: "main",
					},
				}
				gitItem := api.ConfigProviderSpec{}
				_ = gitItem.FromGitConfigProviderSpec(*gitConfig)

				inlineConfig := &api.InlineConfigProviderSpec{
					Name: "inline-config",
					Inline: []api.FileSpec{
						{
							Path:    "/etc/test-config",
							Content: "test configuration content",
						},
					},
				}
				inlineItem := api.ConfigProviderSpec{}
				_ = inlineItem.FromInlineConfigProviderSpec(*inlineConfig)

				httpConfig := &api.HttpConfigProviderSpec{
					Name: "http-config",
					HttpRef: struct {
						FilePath   string  `json:"filePath"`
						Repository string  `json:"repository"`
						Suffix     *string `json:"suffix,omitempty"`
					}{
						FilePath:   "/config/http",
						Repository: "http-repo",
						Suffix:     lo.ToPtr("/config.yaml"),
					},
				}
				httpItem := api.ConfigProviderSpec{}
				_ = httpItem.FromHttpConfigProviderSpec(*httpConfig)

				// Create application providers (union types)
				// Create application volumes (union types)
				imageVolume := api.ApplicationVolume{
					Name: "test-image-volume",
				}
				_ = imageVolume.FromImageVolumeProviderSpec(api.ImageVolumeProviderSpec{
					Image: api.ImageVolumeSource{
						Reference:  "quay.io/flightctl/test-volume:latest",
						PullPolicy: lo.ToPtr(api.PullIfNotPresent),
					},
				})

				imageComposeApp := api.ComposeApplication{
					Name:    lo.ToPtr("test-image-app"),
					AppType: api.AppTypeCompose,
					Volumes: &[]api.ApplicationVolume{imageVolume},
				}
				_ = imageComposeApp.FromImageApplicationProviderSpec(api.ImageApplicationProviderSpec{
					Image: "quay.io/flightctl/test-app:latest",
				})
				var imageAppItem api.ApplicationProviderSpec
				_ = imageAppItem.FromComposeApplication(imageComposeApp)

				inlineComposeApp := api.ComposeApplication{
					Name:    lo.ToPtr("test-inline-app"),
					AppType: api.AppTypeCompose,
					Volumes: &[]api.ApplicationVolume{imageVolume}, // Reuse the same volume
				}
				_ = inlineComposeApp.FromInlineApplicationProviderSpec(api.InlineApplicationProviderSpec{
					Inline: []api.ApplicationContent{
						{
							Path:    "docker-compose.yaml",
							Content: lo.ToPtr("version: '3'\nservices:\n  test:\n    image: alpine\n"),
						},
					},
				})
				var inlineAppItem api.ApplicationProviderSpec
				_ = inlineAppItem.FromComposeApplication(inlineComposeApp)

				// Create resource monitors (union types)
				cpuMonitor := api.ResourceMonitor{}
				_ = cpuMonitor.FromCpuResourceMonitorSpec(api.CpuResourceMonitorSpec{
					MonitorType:      "CPU",
					SamplingInterval: "30s",
					AlertRules: []api.ResourceAlertRule{
						{
							Severity:    api.ResourceAlertSeverityTypeCritical,
							Percentage:  90.0,
							Duration:    "5m",
							Description: "High CPU usage",
						},
					},
				})

				memoryMonitor := api.ResourceMonitor{}
				_ = memoryMonitor.FromMemoryResourceMonitorSpec(api.MemoryResourceMonitorSpec{
					MonitorType:      "Memory",
					SamplingInterval: "30s",
					AlertRules: []api.ResourceAlertRule{
						{
							Severity:    api.ResourceAlertSeverityTypeWarning,
							Percentage:  80.0,
							Duration:    "10m",
							Description: "High memory usage",
						},
					},
				})

				diskMonitor := api.ResourceMonitor{}
				_ = diskMonitor.FromDiskResourceMonitorSpec(api.DiskResourceMonitorSpec{
					MonitorType:      "Disk",
					Path:             "/",
					SamplingInterval: "60s",
					AlertRules: []api.ResourceAlertRule{
						{
							Severity:    api.ResourceAlertSeverityTypeWarning,
							Percentage:  85.0,
							Duration:    "15m",
							Description: "High disk usage",
						},
					},
				})

				// Create consoles
				consoles := []api.DeviceConsole{
					{
						SessionID:       "session-123",
						SessionMetadata: "terminal=xterm",
					},
				}

				// Create decommissioning spec
				decommissioning := &api.DeviceDecommission{
					Target: api.DeviceDecommissionTargetTypeUnenroll,
				}

				// Create systemd spec
				systemd := &struct {
					MatchPatterns *[]string `json:"matchPatterns,omitempty"`
				}{
					MatchPatterns: &[]string{"systemd-*", "docker.service"},
				}

				// Create update policy
				updatePolicy := &api.DeviceUpdatePolicySpec{
					DownloadSchedule: &api.UpdateSchedule{
						At:       api.CronExpression("0 2 * * *"),
						TimeZone: lo.ToPtr("UTC"),
					},
					UpdateSchedule: &api.UpdateSchedule{
						At:       api.CronExpression("0 3 * * *"),
						TimeZone: lo.ToPtr("UTC"),
					},
				}

				return api.Device{
					Metadata: api.ObjectMeta{
						Name:   &name,
						Labels: labels,
						Owner:  owner,
					},
					Spec: &api.DeviceSpec{
						Os:              osSpec,
						Config:          &[]api.ConfigProviderSpec{gitItem, inlineItem, httpItem},
						Applications:    &[]api.ApplicationProviderSpec{imageAppItem, inlineAppItem},
						Resources:       &[]api.ResourceMonitor{cpuMonitor, memoryMonitor, diskMonitor},
						Consoles:        &consoles,
						Decommissioning: decommissioning,
						Systemd:         systemd,
						UpdatePolicy:    updatePolicy,
					},
				}
			}

			// Create the first device with comprehensive spec
			device1 := createComprehensiveTestDevice(orgId, "owned-device", lo.ToPtr("ownerfleet"), nil)
			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, &device1)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device1.Metadata.Name), before, nil, false, err)
			}
			Expect(err).ToNot(HaveOccurred())

			// Get the device from the store
			dev, err := devStore.Get(ctx, orgId, "owned-device")
			Expect(err).ToNot(HaveOccurred())

			// Create the second device with the same comprehensive spec but different labels
			newDev := createComprehensiveTestDevice(orgId, "owned-device", lo.ToPtr("ownerfleet"), &map[string]string{"newkey": "newval"})
			newDev.Metadata.ResourceVersion = dev.Metadata.ResourceVersion

			// This should succeed because only labels (metadata) are different, not the spec
			_, before, _, err = mutateCreateOrReplace(ctx, devStore, orgId, &newDev)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(newDev.Metadata.Name), before, nil, false, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(called).To(BeTrue())
		})

		It("UpdateDeviceStatus", func() {
			// Random Condition to make sure Conditions do get stored
			status := api.NewDeviceStatus()
			condition := api.Condition{
				Type:               api.ConditionTypeDeviceUpdating,
				LastTransitionTime: time.Now(),
				Status:             api.ConditionStatusFalse,
				Reason:             "reason",
				Message:            "message",
			}
			device := api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr("mydevice-1"),
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "newos"},
				},
				Status: &status,
			}
			api.SetStatusCondition(&device.Status.Conditions, condition)
			_, _, err := devStore.UpdateStatus(ctx, orgId, &device, nil)
			Expect(err).ToNot(HaveOccurred())
			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(dev.ApiVersion).To(Equal(model.DeviceAPIVersion()))
			Expect(dev.Kind).To(Equal(api.DeviceKind))
			Expect(dev.Spec.Os.Image).To(Equal("os"))
			Expect(dev.Status.Conditions).ToNot(BeEmpty())
			Expect(api.IsStatusConditionFalse(dev.Status.Conditions, api.ConditionTypeDeviceUpdating)).To(BeTrue())
		})

		It("UpdateOwner", func() {
			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())

			dev.Metadata.Owner = lo.ToPtr("newowner")
			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, dev)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, nil, false, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(called).To(BeTrue())

			dev, err = devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(dev.Metadata.Owner).ToNot(BeNil())
			Expect(*dev.Metadata.Owner).To(Equal("newowner"))

			called = false
			dev.Metadata.Owner = nil
			_, before, _, err = devStore.Mutate(ctx, orgId, lo.FromPtr(dev.Metadata.Name), nil, func(m *devicestore.DeviceMutation) error {
				if m.Device == nil {
					m.Device = dev
					return nil
				}
				if dev.Spec != nil {
					m.Device.Spec = dev.Spec
				}
				if dev.Status != nil {
					m.Device.Status = dev.Status
				}
				store.ApplyObjectMetaUpdate(&m.Device.Metadata, &dev.Metadata, []string{"owner"})
				return nil
			})
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(dev.Metadata.Name), before, nil, false, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(called).To(BeTrue())

			dev, err = devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(dev.Metadata.Owner).To(BeNil())
		})

		It("UpdateDeviceAnnotations", func() {
			firstAnnotations := map[string]string{"key1": "val1", "key2": "val2"}
			err := devStore.UpdateAnnotations(ctx, orgId, "mydevice-1", firstAnnotations, nil)
			Expect(err).ToNot(HaveOccurred())
			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(dev.Metadata.Annotations).ToNot(BeNil())
			Expect(*dev.Metadata.Annotations).To(HaveLen(2))
			Expect((*dev.Metadata.Annotations)["key1"]).To(Equal("val1"))

			err = devStore.UpdateAnnotations(ctx, orgId, "mydevice-1", map[string]string{"key1": "otherval"}, []string{"key2"})
			Expect(err).ToNot(HaveOccurred())
			dev, err = devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(dev.Metadata.Annotations).ToNot(BeNil())
			Expect(*dev.Metadata.Annotations).To(HaveLen(1))
			Expect((*dev.Metadata.Annotations)["key1"]).To(Equal("otherval"))
			_, ok := (*dev.Metadata.Annotations)["key2"]
			Expect(ok).To(BeFalse())

			err = devStore.UpdateAnnotations(ctx, orgId, "mydevice-1", nil, []string{"key1"})
			Expect(err).ToNot(HaveOccurred())
			dev, err = devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(*dev.Metadata.Annotations).To(HaveLen(0))
		})

		It("Mutate sets an annotation from an initial empty value and preserves other annotations", func() {
			err := devStore.UpdateAnnotations(ctx, orgId, "mydevice-1", map[string]string{"unrelated": "kept"}, nil)
			Expect(err).ToNot(HaveOccurred())

			_, _, _, err = devStore.Mutate(ctx, orgId, "mydevice-1", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				Expect(ann["counter"]).To(Equal(""), "mutate should observe the empty string when the key is unset")
				ann["counter"] = "1"
				m.Device.Metadata.Annotations = &ann
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect((*dev.Metadata.Annotations)["counter"]).To(Equal("1"))
			Expect((*dev.Metadata.Annotations)["unrelated"]).To(Equal("kept"), "annotation updates must not clobber unrelated keys")
		})

		It("Mutate reloads annotations on every attempt so sequential updates observe prior values", func() {
			for i := 1; i <= 3; i++ {
				expected := i
				_, _, _, err := devStore.Mutate(ctx, orgId, "mydevice-1", nil, func(m *devicestore.DeviceMutation) error {
					if err := m.RequireExisting(); err != nil {
						return err
					}
					ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
					n := 0
					if ann["counter"] != "" {
						_, err := fmt.Sscanf(ann["counter"], "%d", &n)
						Expect(err).ToNot(HaveOccurred())
					}
					ann["counter"] = fmt.Sprintf("%d", n+1)
					m.Device.Metadata.Annotations = &ann
					return nil
				})
				Expect(err).ToNot(HaveOccurred())

				dev, err := devStore.Get(ctx, orgId, "mydevice-1")
				Expect(err).ToNot(HaveOccurred())
				Expect((*dev.Metadata.Annotations)["counter"]).To(Equal(fmt.Sprintf("%d", expected)))
			}
		})

		It("Mutate is safe against concurrent annotation read-modify-write races (no lost updates)", func() {
			const numWriters = 8
			errCh := make(chan error, numWriters)
			for i := 0; i < numWriters; i++ {
				go func() {
					errCh <- func() error {
						_, _, _, err := devStore.Mutate(ctx, orgId, "mydevice-1", nil, func(m *devicestore.DeviceMutation) error {
							if err := m.RequireExisting(); err != nil {
								return err
							}
							ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
							n := 0
							if ann["counter"] != "" {
								if _, err := fmt.Sscanf(ann["counter"], "%d", &n); err != nil {
									return err
								}
							}
							ann["counter"] = fmt.Sprintf("%d", n+1)
							m.Device.Metadata.Annotations = &ann
							return nil
						})
						return err
					}()
				}()
			}
			for i := 0; i < numWriters; i++ {
				Expect(<-errCh).ToNot(HaveOccurred())
			}

			dev, err := devStore.Get(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect((*dev.Metadata.Annotations)["counter"]).To(Equal(fmt.Sprintf("%d", numWriters)),
				"every concurrent increment must be observed; a lost update would leave the counter below numWriters")
		})

		Context("Device Resume Operations", func() {

			Describe("RemoveConflictPausedAnnotation", func() {
				var (
					labelSelector *selector.LabelSelector
					listParams    store.ListParams
					testId        string
					testDevices   []struct {
						name        string
						labels      map[string]string
						hasConflict bool
					}
				)

				BeforeEach(func() {
					// Generate unique test ID for this test run
					testId = uuid.New().String()

					// Create test devices with unique names and labels
					testDevices = []struct {
						name        string
						labels      map[string]string
						hasConflict bool
					}{
						{fmt.Sprintf("bulk-test-device-1-%s", testId), map[string]string{fmt.Sprintf("env-%s", testId): "staging", fmt.Sprintf("tier-%s", testId): "web"}, true},
						{fmt.Sprintf("bulk-test-device-2-%s", testId), map[string]string{fmt.Sprintf("env-%s", testId): "staging", fmt.Sprintf("tier-%s", testId): "api"}, true},
						{fmt.Sprintf("bulk-test-device-3-%s", testId), map[string]string{fmt.Sprintf("env-%s", testId): "production", fmt.Sprintf("tier-%s", testId): "web"}, true},
						{fmt.Sprintf("bulk-test-device-4-%s", testId), map[string]string{fmt.Sprintf("env-%s", testId): "staging", fmt.Sprintf("tier-%s", testId): "web"}, false}, // no conflict annotation
						{fmt.Sprintf("bulk-test-device-5-%s", testId), map[string]string{fmt.Sprintf("env-%s", testId): "development", fmt.Sprintf("tier-%s", testId): "web"}, true},
					}

					for _, d := range testDevices {
						device := api.Device{
							Metadata: api.ObjectMeta{
								Name:   lo.ToPtr(d.name),
								Labels: &d.labels,
							},
							Spec: &api.DeviceSpec{
								Os: &api.DeviceOsSpec{Image: "test-os"},
							},
						}

						_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)

						if callback != nil {

							callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

						}
						Expect(err).ToNot(HaveOccurred())

						if d.hasConflict {
							err = devStore.UpdateAnnotations(ctx, orgId, d.name, map[string]string{api.DeviceAnnotationConflictPaused: "true"}, nil)
							Expect(err).ToNot(HaveOccurred())
						}
					}
				})

				It("should remove annotation from devices matching label selector", func() {
					// Create label selector using the unique test ID
					var err error
					labelSelector, err = selector.NewLabelSelector(fmt.Sprintf("env-%s=staging", testId))
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					// Resume devices with env=staging
					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					Expect(count).To(Equal(int64(2))) // device-1 and device-2 have annotation

					// Verify correct devices had annotation removed
					dev1, err := devStore.Get(ctx, orgId, testDevices[0].name) // device-1
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation := (*dev1.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeFalse())

					dev2, err := devStore.Get(ctx, orgId, testDevices[1].name) // device-2
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation = (*dev2.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeFalse())

					// Verify devices not matching selector still have annotation
					dev3, err := devStore.Get(ctx, orgId, testDevices[2].name) // device-3 (production)
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation = (*dev3.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeTrue())

					// Verify device without annotation was not affected
					dev4, err := devStore.Get(ctx, orgId, testDevices[3].name) // device-4 (no annotation)
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation = (*dev4.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeFalse())
				})

				It("should return zero count when no devices match selector", func() {
					labelSelector, err := selector.NewLabelSelector(fmt.Sprintf("env-%s=nonexistent", testId))
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					Expect(count).To(Equal(int64(0)))
				})

				It("should return zero count when matching devices have no conflictPaused annotation", func() {
					// Select device-4 which matches but has no conflictPaused annotation
					labelSelector, err := selector.NewLabelSelector(fmt.Sprintf("env-%s=staging,tier-%s=web", testId, testId))
					Expect(err).ToNot(HaveOccurred())

					// First remove annotation from device-1 using bulk method to leave only device-4 matching
					device1Selector, err := selector.NewLabelSelector(fmt.Sprintf("env-%s=staging,tier-%s=web", testId, testId))
					Expect(err).ToNot(HaveOccurred())

					// Create a more specific selector that only matches device-1
					device1FieldSelector, err := selector.NewFieldSelectorFromMap(map[string]string{"metadata.name": testDevices[0].name})
					Expect(err).ToNot(HaveOccurred())

					device1ListParams := store.ListParams{
						LabelSelector: device1Selector,
						FieldSelector: device1FieldSelector,
					}
					_, _, err = devStore.RemoveConflictPausedAnnotation(ctx, orgId, device1ListParams)
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					Expect(count).To(Equal(int64(0))) // device-4 matches but has no annotation
				})

				It("should handle complex label selectors with multiple conditions", func() {
					// Select devices with env=staging AND tier!=api (should match device-1 and device-4)
					labelSelector, err := selector.NewLabelSelector(fmt.Sprintf("env-%s=staging,tier-%s!=api", testId, testId))
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					Expect(count).To(Equal(int64(1))) // Only device-1 has both matching labels AND annotation

					// Verify device-1 annotation removed
					dev1, err := devStore.Get(ctx, orgId, testDevices[0].name)
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation := (*dev1.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeFalse())

					// Verify device-2 still has annotation (doesn't match tier!=api)
					dev2, err := devStore.Get(ctx, orgId, testDevices[1].name)
					Expect(err).ToNot(HaveOccurred())
					_, hasAnnotation = (*dev2.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
					Expect(hasAnnotation).To(BeTrue())
				})

				It("should increment resource version for updated devices", func() {
					// Get initial versions for devices that will be updated
					dev1, err := devStore.Get(ctx, orgId, testDevices[0].name)
					Expect(err).ToNot(HaveOccurred())
					initialVersion1 := *dev1.Metadata.ResourceVersion

					dev2, err := devStore.Get(ctx, orgId, testDevices[1].name)
					Expect(err).ToNot(HaveOccurred())
					initialVersion2 := *dev2.Metadata.ResourceVersion

					// Resume devices with env=staging
					labelSelector, err := selector.NewLabelSelector(fmt.Sprintf("env-%s=staging", testId))
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					Expect(count).To(Equal(int64(2)))

					// Verify resource versions incremented for updated devices
					dev1, err = devStore.Get(ctx, orgId, testDevices[0].name)
					Expect(err).ToNot(HaveOccurred())
					Expect(*dev1.Metadata.ResourceVersion).ToNot(Equal(initialVersion1))

					dev2, err = devStore.Get(ctx, orgId, testDevices[1].name)
					Expect(err).ToNot(HaveOccurred())
					Expect(*dev2.Metadata.ResourceVersion).ToNot(Equal(initialVersion2))

					// Verify devices not updated have unchanged versions
					dev3, err := devStore.Get(ctx, orgId, testDevices[2].name)
					Expect(err).ToNot(HaveOccurred())
					Expect(*dev3.Metadata.ResourceVersion).To(Equal("2")) // Should be version after annotation was added

					dev4, err := devStore.Get(ctx, orgId, testDevices[3].name)
					Expect(err).ToNot(HaveOccurred())
					Expect(*dev4.Metadata.ResourceVersion).To(Equal("1")) // Should be initial version (no annotation was added)
				})

				It("should handle empty label selector (match all devices)", func() {
					// Empty label selector should match all devices
					labelSelector, err := selector.NewLabelSelector("")
					Expect(err).ToNot(HaveOccurred())

					listParams = store.ListParams{
						LabelSelector: labelSelector,
					}

					count, _, err := devStore.RemoveConflictPausedAnnotation(ctx, orgId, listParams)
					Expect(err).ToNot(HaveOccurred())
					// Should match all devices with conflictPaused annotation (4 out of 5 test devices)
					// Since we're using unique devices per test, we know exactly how many should match
					Expect(count).To(Equal(int64(4))) // The 4 test devices with annotations
				})
			})
		})

		It("GetRendered", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "dev", nil, nil, nil)

			// No rendered version
			_, err := devStore.GetRendered(ctx, orgId, "dev", nil, "")
			Expect(err).To(HaveOccurred())
			Expect(err).Should(MatchError(flterrors.ErrNoRenderedVersion))

			firstConfig, err := createTestConfigProvider("this is the first config")
			Expect(err).ToNot(HaveOccurred())

			// Set first rendered config
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "hash1" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "hash1"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       firstConfig,
					Applications: "",
					OsImage:      "",
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			// Verify rendered config is encrypted at rest
			var rawDevice model.Device
			Expect(db.WithContext(ctx).Where("org_id = ? AND name = ?", orgId, "dev").First(&rawDevice).Error).To(Succeed())
			Expect(rawDevice.RenderedConfig).ToNot(BeNil())
			Expect(string(rawDevice.RenderedConfig.Data)).ToNot(ContainSubstring("this is the first config"),
				"rendered config should be encrypted at rest")
			// RawMessage holds the JSON string token: "enc:v1:default:..."
			// Unmarshal extracts the inner string for decryption.
			var encStr string
			Expect(json.Unmarshal(rawDevice.RenderedConfig.Data, &encStr)).To(Succeed())
			plaintext, wasEncrypted, err := encryption.Decrypt(ctx, encryption.Ciphertext(encStr))
			Expect(err).ToNot(HaveOccurred())
			Expect(wasEncrypted).To(BeTrue(), "rendered config should be encrypted")
			Expect(string(plaintext)).To(ContainSubstring("this is the first config"))

			// Getting first rendered config (decrypts transparently)
			renderedDevice, err := devStore.GetRendered(ctx, orgId, "dev", nil, "")
			Expect(err).ToNot(HaveOccurred())
			renderedConfig := *renderedDevice.Spec.Config
			Expect(len(renderedConfig)).To(BeNumerically(">", 0))
			provider, err := renderedConfig[0].AsInlineConfigProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(provider.Inline).ToNot(BeEmpty())
			Expect(provider.Inline[0].Content).To(Equal("this is the first config"))
			Expect(renderedDevice.Spec.Os.Image).To(Equal("os"))
			Expect(renderedDevice.Version()).To(Equal("1"))

			// Passing correct renderedVersion
			renderedDevice, err = devStore.GetRendered(ctx, orgId, "dev", lo.ToPtr("1"), "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedDevice).To(BeNil())

			// Set second rendered config
			secondConfig, err := createTestConfigProvider("this is the second config")
			Expect(err).ToNot(HaveOccurred())
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "hash2" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "hash2"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       secondConfig,
					Applications: "",
					OsImage:      "",
				}
				return nil
			})
			Expect(err).ToNot(HaveOccurred())

			// Passing previous renderedVersion
			renderedDevice, err = devStore.GetRendered(ctx, orgId, "dev", lo.ToPtr("1"), "")
			Expect(err).ToNot(HaveOccurred())
			renderedConfig = *renderedDevice.Spec.Config
			Expect(len(renderedConfig)).To(BeNumerically(">", 0))
			provider, err = renderedConfig[0].AsInlineConfigProviderSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(provider.Inline).ToNot(BeEmpty())
			Expect(provider.Inline[0].Content).To(Equal("this is the second config"))
			Expect(renderedDevice.Spec.Os.Image).To(Equal("os"))
			Expect(renderedDevice.Version()).To(Equal("2"))
		})

		It("UpdateRendered forceUpdate bypasses the specUnchanged short-circuit", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "dev-force-update", nil, nil, nil)

			config, err := createTestConfigProvider("initial config")
			Expect(err).ToNot(HaveOccurred())

			var firstVersion string

			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-force-update", nil, func(m *devicestore.DeviceMutation) error {

				if err := m.RequireExisting(); err != nil {

					return err

				}

				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))

				var status *domain.DeviceStatus

				if m.Device.Status != nil {

					status = m.Device.Status

				}

				next, err := domain.GetNextDeviceRenderedVersion(ann, status)

				if err != nil {

					return err

				}

				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "samehash" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {

					return store.ErrMutateSkipWrite

				}

				ann[domain.DeviceAnnotationRenderedVersion] = next

				ann[domain.DeviceAnnotationRenderedSpecHash] = "samehash"

				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {

					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]

				}

				m.Device.Metadata.Annotations = &ann

				m.Rendered = &devicestore.DeviceRendered{

					Config: config,

					Applications: "",

					OsImage: "quay.io/org/os:v1",
				}

				firstVersion = next

				return nil

			})
			Expect(err).ToNot(HaveOccurred())
			Expect(firstVersion).ToNot(BeEmpty())

			// Verify the osImage round-trips through GetRendered.
			renderedDevice, err := devStore.GetRendered(ctx, orgId, "dev-force-update", nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedDevice.Spec.Os).ToNot(BeNil())
			Expect(renderedDevice.Spec.Os.Image).To(Equal("quay.io/org/os:v1"))

			// Same specHash, no config fingerprints, forceUpdate=false: short-circuits as a no-op.
			var noopVersion string
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-force-update", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "samehash" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "samehash"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       config,
					Applications: "",
					OsImage:      "quay.io/org/os:v1",
				}
				noopVersion = next
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(noopVersion).To(BeEmpty())

			// Same specHash, no config fingerprints, forceUpdate=true: must still persist and
			// advance the rendered version, e.g. to reflect a device-level application lifecycle
			// annotation change that isn't captured by specHash at all.
			var forcedVersion string
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-force-update", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "samehash" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !true {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "samehash"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       config,
					Applications: "",
					OsImage:      "quay.io/org/os:v1",
				}
				forcedVersion = next
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(forcedVersion).ToNot(BeEmpty())
			Expect(forcedVersion).ToNot(Equal(firstVersion))

			// Update with an empty osImage to clear the previously stored rendered OS.
			var clearedVersion string
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-force-update", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "clearhash" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "clearhash"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       config,
					Applications: "",
					OsImage:      "",
				}
				clearedVersion = next
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(clearedVersion).ToNot(BeEmpty())

			// When rendered osImage is empty, GetRendered falls back to the declarative spec's OS image.
			renderedDevice, err = devStore.GetRendered(ctx, orgId, "dev-force-update", nil, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(renderedDevice.Spec.Os).ToNot(BeNil())
			Expect(renderedDevice.Spec.Os.Image).To(Equal("os"))
		})

		It("UpdateRendered persists status in the same resource_version bump", func() {
			testutil.CreateTestDevice(ctx, devStore, orgId, "dev-render-status", nil, nil, nil)

			before, err := devStore.Get(ctx, orgId, "dev-render-status")
			Expect(err).ToNot(HaveOccurred())
			beforeRV := lo.FromPtr(before.Metadata.ResourceVersion)
			beforeConditionCount := len(before.Status.Conditions)

			config, err := createTestConfigProvider("rendered with status")
			Expect(err).ToNot(HaveOccurred())

			mutatorCalls := 0
			var version string
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-render-status", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "hash-status" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "hash-status"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       config,
					Applications: "",
					OsImage:      "",
				}
				func(device *domain.Device) bool {
					mutatorCalls++
					Expect(device.Version()).ToNot(BeEmpty())
					if device.Status == nil {
						device.Status = lo.ToPtr(domain.NewDeviceStatus())
					}
					device.Status.Updated.Status = domain.DeviceUpdatedStatusOutOfDate
					device.Status.Updated.Info = lo.ToPtr("rendered ahead of agent")
					return true
				}(m.Device)
				domain.SetStatusCondition(&m.Device.Status.Conditions, domain.Condition{
					Type:   domain.ConditionTypeDeviceSpecValid,
					Status: domain.ConditionStatusTrue,
					Reason: "Valid",
				})
				version = next
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(version).ToNot(BeEmpty())
			Expect(mutatorCalls).To(Equal(1))

			after, err := devStore.Get(ctx, orgId, "dev-render-status")
			Expect(err).ToNot(HaveOccurred())
			Expect(lo.FromPtr(after.Metadata.ResourceVersion)).ToNot(Equal(beforeRV))
			Expect(after.Status.Updated.Status).To(Equal(domain.DeviceUpdatedStatusOutOfDate))
			Expect(lo.FromPtr(after.Status.Updated.Info)).To(Equal("rendered ahead of agent"))
			specValid := domain.FindStatusCondition(after.Status.Conditions, domain.ConditionTypeDeviceSpecValid)
			Expect(specValid).ToNot(BeNil())
			Expect(specValid.Status).To(Equal(domain.ConditionStatusTrue))
			Expect(specValid.Reason).To(Equal("Valid"))
			// SpecValid is newly added on top of whatever device-owned conditions already
			// existed; it must not also duplicate itself (or any other service-managed
			// condition) into the status column alongside service_conditions.
			Expect(after.Status.Conditions).To(HaveLen(beforeConditionCount+1),
				"the service-managed SpecValid condition must live only in service_conditions, not duplicated into status")

			// A second render that also mutates status must not duplicate service-managed
			// conditions (or DependencySync) into the status column on top of the first render.
			config2, err := createTestConfigProvider("rendered with status, second render")
			Expect(err).ToNot(HaveOccurred())
			var version2 string
			_, _, _, err = devStore.Mutate(ctx, orgId, "dev-render-status", nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				ann := util.EnsureMap(lo.FromPtr(m.Device.Metadata.Annotations))
				var status *domain.DeviceStatus
				if m.Device.Status != nil {
					status = m.Device.Status
				}
				next, err := domain.GetNextDeviceRenderedVersion(ann, status)
				if err != nil {
					return err
				}
				if lo.HasKey(ann, domain.DeviceAnnotationRenderedSpecHash) && ann[domain.DeviceAnnotationRenderedSpecHash] == "hash-status-2" && len(([]domain.DependencySyncConfigRefStatus)(nil)) == 0 && !false {
					return store.ErrMutateSkipWrite
				}
				ann[domain.DeviceAnnotationRenderedVersion] = next
				ann[domain.DeviceAnnotationRenderedSpecHash] = "hash-status-2"
				if lo.HasKey(ann, domain.DeviceAnnotationTemplateVersion) {
					ann[domain.DeviceAnnotationRenderedTemplateVersion] = ann[domain.DeviceAnnotationTemplateVersion]
				}
				m.Device.Metadata.Annotations = &ann
				m.Rendered = &devicestore.DeviceRendered{
					Config:       config2,
					Applications: "",
					OsImage:      "",
				}
				func(device *domain.Device) bool {
					device.Status.Updated.Status = domain.DeviceUpdatedStatusUpdating
					return true
				}(m.Device)
				domain.SetStatusCondition(&m.Device.Status.Conditions, domain.Condition{
					Type:   domain.ConditionTypeDeviceSpecValid,
					Status: domain.ConditionStatusTrue,
					Reason: "Valid",
				})
				version2 = next
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(version2).ToNot(BeEmpty())

			afterSecond, err := devStore.Get(ctx, orgId, "dev-render-status")
			Expect(err).ToNot(HaveOccurred())
			Expect(afterSecond.Status.Conditions).To(HaveLen(beforeConditionCount+1),
				"repeated renders must not accumulate duplicate service-managed conditions in status")
			Expect(afterSecond.Status.DependencySync).To(BeNil())
		})

		It("OverwriteRepositoryRefs", func() {
			repositoryStore := repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
			err := testutil.CreateRepositories(ctx, 2, repositoryStore, orgId)
			Expect(err).ToNot(HaveOccurred())

			err = devStore.OverwriteRepositoryRefs(ctx, orgId, "mydevice-1", "myrepository-1")
			Expect(err).ToNot(HaveOccurred())
			repos, err := devStore.GetRepositoryRefs(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(repos.Items).To(HaveLen(1))
			Expect(*(repos.Items[0]).Metadata.Name).To(Equal("myrepository-1"))

			devs, err := repositoryStore.GetDeviceRefs(ctx, orgId, "myrepository-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(devs.Items).To(HaveLen(1))
			Expect(*(devs.Items[0]).Metadata.Name).To(Equal("mydevice-1"))

			err = devStore.OverwriteRepositoryRefs(ctx, orgId, "mydevice-1", "myrepository-2")
			Expect(err).ToNot(HaveOccurred())
			repos, err = devStore.GetRepositoryRefs(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(repos.Items).To(HaveLen(1))
			Expect(*(repos.Items[0]).Metadata.Name).To(Equal("myrepository-2"))

			devs, err = repositoryStore.GetDeviceRefs(ctx, orgId, "myrepository-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(devs.Items).To(HaveLen(0))

			devs, err = repositoryStore.GetDeviceRefs(ctx, orgId, "myrepository-2")
			Expect(err).ToNot(HaveOccurred())
			Expect(devs.Items).To(HaveLen(1))
			Expect(*(devs.Items[0]).Metadata.Name).To(Equal("mydevice-1"))
		})

		It("Delete device with repo association", func() {
			repositoryStore := repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store"))
			err := testutil.CreateRepositories(ctx, 1, repositoryStore, orgId)
			Expect(err).ToNot(HaveOccurred())

			err = devStore.OverwriteRepositoryRefs(ctx, orgId, "mydevice-1", "myrepository-1")
			Expect(err).ToNot(HaveOccurred())
			repos, err := devStore.GetRepositoryRefs(ctx, orgId, "mydevice-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(repos.Items).To(HaveLen(1))
			Expect(*(repos.Items[0]).Metadata.Name).To(Equal("myrepository-1"))

			deleted, err := devStore.Delete(ctx, orgId, "mydevice-1", callback)
			Expect(err).ToNot(HaveOccurred())
			Expect(deleted).NotTo(Equal(uuid.Nil))
			Expect(called).To(BeTrue())
		})

		It("DeviceSpecsAreEqual integration scenarios", func() {
			// Test DeviceSpecsAreEqual in realistic database scenarios

			// Create a device with complex spec including union types and maps
			gitConfig := api.ConfigProviderSpec{}
			err := gitConfig.FromGitConfigProviderSpec(api.GitConfigProviderSpec{
				Name: "test-git-config",
				GitRef: struct {
					Path           string `json:"path"`
					Repository     string `json:"repository"`
					TargetRevision string `json:"targetRevision"`
				}{
					Path:           "/config/path",
					Repository:     "test-repo",
					TargetRevision: "main",
				},
			})
			Expect(err).ToNot(HaveOccurred())

			inlineConfig := api.ConfigProviderSpec{}
			err = inlineConfig.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{
				Name: "test-inline-config",
				Inline: []api.FileSpec{
					{Path: "/file1.yaml", Content: "key1: value1"},
					{Path: "/file2.yaml", Content: "key2: value2"},
				},
			})
			Expect(err).ToNot(HaveOccurred())

			// Create compose application with env vars
			testComposeApp := api.ComposeApplication{
				Name:    lo.ToPtr("test-app"),
				AppType: api.AppTypeCompose,
				EnvVars: &map[string]string{
					"ENV1": "value1",
					"ENV2": "value2",
					"ENV3": "value3",
				},
			}
			_ = testComposeApp.FromImageApplicationProviderSpec(api.ImageApplicationProviderSpec{
				Image: "quay.io/test/app:v1",
			})
			var testAppSpec api.ApplicationProviderSpec
			_ = testAppSpec.FromComposeApplication(testComposeApp)

			originalSpec := api.DeviceSpec{
				Os: &api.DeviceOsSpec{
					Image: "quay.io/test/os:v1.0.0",
				},
				Config:       &[]api.ConfigProviderSpec{gitConfig, inlineConfig},
				Applications: &[]api.ApplicationProviderSpec{testAppSpec},
				UpdatePolicy: &api.DeviceUpdatePolicySpec{
					DownloadSchedule: &api.UpdateSchedule{
						At:       api.CronExpression("0 2 * * *"),
						TimeZone: lo.ToPtr("UTC"),
					},
				},
			}

			device := api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr("complex-device"),
					Labels: &map[string]string{
						"environment": "test",
						"team":        "integration",
						"version":     "v1.0.0",
					},
				},
				Spec: &originalSpec,
			}

			// Store the device in database
			_, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, &device)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, created, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(BeTrue())

			// Retrieve the device from database
			retrieved, err := devStore.Get(ctx, orgId, "complex-device")
			Expect(err).ToNot(HaveOccurred())

			// Test: Specs should be equal after database round-trip
			Expect(domain.DeviceSpecsAreEqual(originalSpec, *retrieved.Spec)).To(BeTrue(),
				"DeviceSpec should be equal after database round-trip")

			// Test: Create equivalent spec with different map ordering
			equivComposeApp := api.ComposeApplication{
				Name:    lo.ToPtr("test-app"),
				AppType: api.AppTypeCompose,
				EnvVars: &map[string]string{
					"ENV3": "value3", // Different key order
					"ENV1": "value1",
					"ENV2": "value2",
				},
			}
			_ = equivComposeApp.FromImageApplicationProviderSpec(api.ImageApplicationProviderSpec{
				Image: "quay.io/test/app:v1",
			})
			var equivAppSpec api.ApplicationProviderSpec
			_ = equivAppSpec.FromComposeApplication(equivComposeApp)

			equivalentSpec := api.DeviceSpec{
				Os: &api.DeviceOsSpec{
					Image: "quay.io/test/os:v1.0.0",
				},
				Config:       &[]api.ConfigProviderSpec{gitConfig, inlineConfig},
				Applications: &[]api.ApplicationProviderSpec{equivAppSpec},
				UpdatePolicy: &api.DeviceUpdatePolicySpec{
					DownloadSchedule: &api.UpdateSchedule{
						At:       api.CronExpression("0 2 * * *"),
						TimeZone: lo.ToPtr("UTC"),
					},
				},
			}

			// Test: Specs should be equal despite different map ordering
			Expect(domain.DeviceSpecsAreEqual(originalSpec, equivalentSpec)).To(BeTrue(),
				"DeviceSpecs should be equal despite different map key ordering")

			// Test: JSON serialization consistency
			originalJSON, err := json.Marshal(originalSpec)
			Expect(err).ToNot(HaveOccurred())

			retrievedJSON, err := json.Marshal(*retrieved.Spec)
			Expect(err).ToNot(HaveOccurred())

			var originalParsed, retrievedParsed interface{}
			err = json.Unmarshal(originalJSON, &originalParsed)
			Expect(err).ToNot(HaveOccurred())
			err = json.Unmarshal(retrievedJSON, &retrievedParsed)
			Expect(err).ToNot(HaveOccurred())

			// The normalized comparison should work
			Expect(originalParsed).To(Equal(retrievedParsed),
				"JSON-normalized DeviceSpecs should be equal")

			// Test: Different configs should not be equal
			differentConfig := api.ConfigProviderSpec{}
			err = differentConfig.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{
				Name: "different-config",
				Inline: []api.FileSpec{
					{Path: "/different.yaml", Content: "different: content"},
				},
			})
			Expect(err).ToNot(HaveOccurred())

			differentSpec := originalSpec
			differentSpec.Config = &[]api.ConfigProviderSpec{differentConfig}

			Expect(domain.DeviceSpecsAreEqual(originalSpec, differentSpec)).To(BeFalse(),
				"DeviceSpecs with different configs should not be equal")

			// Test: nil vs empty slice differences
			nilSliceSpec := originalSpec
			nilSliceSpec.Applications = nil

			emptySliceSpec := originalSpec
			emptySliceSpec.Applications = &[]api.ApplicationProviderSpec{}

			Expect(domain.DeviceSpecsAreEqual(nilSliceSpec, emptySliceSpec)).To(BeFalse(),
				"DeviceSpecs with nil vs empty slice should not be equal")
		})

		It("FleetSpec database scenarios", func() {
			// Test FleetSpecsAreEqual in realistic fleet scenarios
			fleetStore := fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))

			originalFleetSpec := api.FleetSpec{
				Selector: &api.LabelSelector{
					MatchLabels: &map[string]string{
						"environment": "production",
						"team":        "backend",
						"zone":        "us-east-1",
					},
				},
				Template: struct {
					Metadata *api.ObjectMeta `json:"metadata,omitempty"`
					Spec     api.DeviceSpec  `json:"spec"`
				}{
					Metadata: &api.ObjectMeta{
						Labels: &map[string]string{
							"fleet":   "web-servers",
							"version": "v1.0.0",
							"tier":    "production",
						},
					},
					Spec: api.DeviceSpec{
						Os: &api.DeviceOsSpec{
							Image: "quay.io/fleet/web-server:v1.0.0",
						},
					},
				},
				RolloutPolicy: &api.RolloutPolicy{
					DisruptionBudget: &api.DisruptionBudget{
						MaxUnavailable: lo.ToPtr(2),
					},
				},
			}

			fleet := api.Fleet{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr("test-fleet"),
				},
				Spec: originalFleetSpec,
			}

			// Store fleet in database
			_, err := fleetStore.Create(ctx, orgId, &fleet)
			Expect(err).ToNot(HaveOccurred())

			// Retrieve fleet from database
			retrieved, err := fleetStore.Get(ctx, orgId, "test-fleet")
			Expect(err).ToNot(HaveOccurred())

			// Test: FleetSpecs should be equal after database round-trip
			Expect(domain.FleetSpecsAreEqual(originalFleetSpec, retrieved.Spec)).To(BeTrue(),
				"FleetSpec should be equal after database round-trip")

			// Test: Create equivalent spec with different map ordering
			equivalentFleetSpec := api.FleetSpec{
				Selector: &api.LabelSelector{
					MatchLabels: &map[string]string{
						"zone":        "us-east-1", // Different order
						"environment": "production",
						"team":        "backend",
					},
				},
				Template: struct {
					Metadata *api.ObjectMeta `json:"metadata,omitempty"`
					Spec     api.DeviceSpec  `json:"spec"`
				}{
					Metadata: &api.ObjectMeta{
						Labels: &map[string]string{
							"tier":    "production", // Different order
							"fleet":   "web-servers",
							"version": "v1.0.0",
						},
					},
					Spec: api.DeviceSpec{
						Os: &api.DeviceOsSpec{
							Image: "quay.io/fleet/web-server:v1.0.0",
						},
					},
				},
				RolloutPolicy: &api.RolloutPolicy{
					DisruptionBudget: &api.DisruptionBudget{
						MaxUnavailable: lo.ToPtr(2),
					},
				},
			}

			// Test: FleetSpecs should be equal despite map ordering differences
			Expect(domain.FleetSpecsAreEqual(originalFleetSpec, equivalentFleetSpec)).To(BeTrue(),
				"FleetSpecs should be equal despite different map key ordering")

			// Test: Different rollout policies should not be equal
			differentFleetSpec := originalFleetSpec
			differentFleetSpec.RolloutPolicy = &api.RolloutPolicy{
				DisruptionBudget: &api.DisruptionBudget{
					MaxUnavailable: lo.ToPtr(1), // Different value
				},
			}

			Expect(domain.FleetSpecsAreEqual(originalFleetSpec, differentFleetSpec)).To(BeFalse(),
				"FleetSpecs with different rollout policies should not be equal")
		})

		It("CountByOrgAndStatus", func() {
			// Create a few devices with fleet assignments
			testutil.CreateTestDevice(ctx, devStore, orgId, "fleet-device-1", lo.ToPtr("Fleet/test-fleet"), nil, nil)
			testutil.CreateTestDevice(ctx, devStore, orgId, "fleet-device-2", lo.ToPtr("Fleet/test-fleet"), nil, nil)

			// Test CountByOrgAndStatus with groupByFleet=true
			results, err := devStore.CountByOrgAndStatus(ctx, &orgId, devicestore.DeviceStatusTypeSummary, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(results).ToNot(BeEmpty())

			// Verify we get results grouped by fleet
			fleetCounts := make(map[string]int64)
			for _, result := range results {
				Expect(result.OrgID).To(Equal(orgId.String()))
				fleetCounts[result.Fleet] += result.Count
			}

			// Should have devices in both "" fleet (original 3 devices with nil owner) and "Fleet/test-fleet" (2 new devices)
			Expect(fleetCounts[""]).To(Equal(int64(3)))                 // mydevice-1,2,3 (no fleet assignment = empty string)
			Expect(fleetCounts["Fleet/test-fleet"]).To(Equal(int64(2))) // fleet-device-1,2

			// Test CountByOrgAndStatus with groupByFleet=false
			results, err = devStore.CountByOrgAndStatus(ctx, &orgId, devicestore.DeviceStatusTypeSummary, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(results).ToNot(BeEmpty())

			// All devices should be aggregated without fleet grouping (Fleet field will be empty)
			totalCount := int64(0)
			for _, result := range results {
				Expect(result.Fleet).To(Equal("")) // No fleet field selected when groupByFleet=false
				totalCount += result.Count
			}
			Expect(totalCount).To(Equal(int64(5))) // All 5 devices

			// Test different status types
			results, err = devStore.CountByOrgAndStatus(ctx, &orgId, devicestore.DeviceStatusTypeApplication, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(results).ToNot(BeEmpty())

			results, err = devStore.CountByOrgAndStatus(ctx, &orgId, devicestore.DeviceStatusTypeUpdate, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(results).ToNot(BeEmpty())

			// Test with nil orgId
			results, err = devStore.CountByOrgAndStatus(ctx, nil, devicestore.DeviceStatusTypeSummary, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(results).ToNot(BeEmpty())

			// Verify organization ID is included in results
			for _, result := range results {
				Expect(result.OrgID).To(Equal(orgId.String()))
			}
		})

	})

	Context("Healthcheck", func() {
		It("should update last_seen column for specified devices", func() {
			// Create test devices
			device1Name := "healthcheck-device-1"
			device2Name := "healthcheck-device-2"
			device3Name := "healthcheck-device-3"

			devices := []*api.Device{
				{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(device1Name)},
					Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "test-image"}},
					Status: &api.DeviceStatus{
						LastSeen: lo.ToPtr(time.Now().Add(-1 * time.Hour)), // Old timestamp
						Summary:  api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusOnline},
					},
				},
				{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(device2Name)},
					Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "test-image"}},
					Status: &api.DeviceStatus{
						LastSeen: lo.ToPtr(time.Now().Add(-2 * time.Hour)), // Old timestamp
						Summary:  api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusOnline},
					},
				},
				{
					Metadata: api.ObjectMeta{Name: lo.ToPtr(device3Name)},
					Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "test-image"}},
					Status: &api.DeviceStatus{
						LastSeen: lo.ToPtr(time.Now().Add(-3 * time.Hour)), // Old timestamp
						Summary:  api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusOnline},
					},
				},
			}

			// Create the devices
			for _, device := range devices {
				_, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, device)
				if callback != nil {
					callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, created, err)
				}
				Expect(err).ToNot(HaveOccurred())
				Expect(created).To(BeTrue())
				setLastSeen(db, orgId, *device.Metadata.Name, *device.Status.LastSeen)
			}

			// Record initial last_seen values
			initialLastSeen := make(map[string]*time.Time)
			for _, deviceName := range []string{device1Name, device2Name, device3Name} {
				lastSeen, err := devStore.GetLastSeen(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())
				initialLastSeen[deviceName] = lastSeen
			}

			// Wait a bit to ensure timestamp difference
			time.Sleep(100 * time.Millisecond)

			// Execute: Run healthcheck on devices 1 and 2 only
			deviceNames := []string{device1Name, device2Name}
			err := devStore.Healthcheck(ctx, orgId, deviceNames)
			Expect(err).ToNot(HaveOccurred())

			// Verify: Check that devices 1 and 2 have updated last_seen
			for _, deviceName := range deviceNames {
				lastSeen, err := devStore.GetLastSeen(ctx, orgId, deviceName)
				Expect(err).ToNot(HaveOccurred())

				// last_seen should be updated (newer than initial)
				Expect(lastSeen).ToNot(BeNil())
				Expect(lastSeen.After(*initialLastSeen[deviceName])).To(BeTrue(),
					"Device %s should have updated last_seen", deviceName)
			}

			// Verify: Check that device 3 was NOT updated
			lastSeen, err := devStore.GetLastSeen(ctx, orgId, device3Name)
			Expect(err).ToNot(HaveOccurred())
			Expect(lastSeen).To(Equal(initialLastSeen[device3Name]),
				"Device 3 should NOT have updated last_seen")
		})

		It("should handle empty device list gracefully", func() {
			// Execute: Run healthcheck with empty list
			err := devStore.Healthcheck(ctx, orgId, []string{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should handle non-existent devices gracefully", func() {
			// Execute: Run healthcheck on non-existent devices
			err := devStore.Healthcheck(ctx, orgId, []string{"non-existent-device-1", "non-existent-device-2"})
			Expect(err).ToNot(HaveOccurred())
		})

		It("should update last_seen without affecting resource_version", func() {
			// Create a test device
			deviceName := "healthcheck-last-seen-test"
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
				Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "test-image"}},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusOnline},
				},
			}

			// Create the device
			createdDevice, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, device)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, createdDevice, created, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(BeTrue())

			// Execute: Run healthcheck
			err = devStore.Healthcheck(ctx, orgId, []string{deviceName})
			Expect(err).ToNot(HaveOccurred())

			// Record initial resource version and last_seen
			initialResourceVersion := *createdDevice.Metadata.ResourceVersion
			initialLastSeen, err := devStore.GetLastSeen(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(initialLastSeen).ToNot(BeNil())

			// Wait a bit to ensure timestamp difference
			time.Sleep(100 * time.Millisecond)

			// Execute: Run healthcheck
			err = devStore.Healthcheck(ctx, orgId, []string{deviceName})
			Expect(err).ToNot(HaveOccurred())

			// Verify: Check that resource version was NOT changed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(*updatedDevice.Metadata.ResourceVersion).To(Equal(initialResourceVersion), "resource version should NOT be changed by healthcheck")

			// Verify: Check that last_seen was updated
			updatedLastSeen, err := devStore.GetLastSeen(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedLastSeen).ToNot(BeNil())
			Expect(updatedLastSeen.After(*initialLastSeen)).To(BeTrue(), "last_seen should be updated by healthcheck")
		})

		It("should handle mixed existing and non-existent devices", func() {
			// Create one test device
			deviceName := "healthcheck-mixed-test"
			device := &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
				Spec:     &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "test-image"}},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusOnline},
				},
			}

			// Create the device
			_, before, created, err := mutateCreateOrReplace(ctx, devStore, orgId, device)
			if callback != nil {
				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, created, err)
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(BeTrue())
			initialLastSeen := time.Now().Add(-1 * time.Hour)
			setLastSeen(db, orgId, deviceName, initialLastSeen)

			// Wait a bit to ensure timestamp difference
			time.Sleep(100 * time.Millisecond)

			// Execute: Run healthcheck on mix of existing and non-existent devices
			deviceNames := []string{deviceName, "non-existent-device-1", "non-existent-device-2"}
			err = devStore.Healthcheck(ctx, orgId, deviceNames)
			Expect(err).ToNot(HaveOccurred())

			// Verify: Check that the existing device was updated
			updatedLastSeen, err := devStore.GetLastSeen(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedLastSeen).ToNot(BeNil())
			Expect(updatedLastSeen.After(initialLastSeen)).To(BeTrue())
		})
	})

	Context("ProcessAwaitingReconnectAnnotation", func() {
		It("When a capability-blocked device reconnects at the retained version it should remain OutOfDate", func() {
			const name, version = "blocked-reconnecting-device", "5"
			status := api.NewDeviceStatus()
			status.Updated = api.DeviceUpdatedStatus{Status: api.DeviceUpdatedStatusOutOfDate, Info: lo.ToPtr("Agent capability required")}
			status.Conditions = []api.Condition{{Type: api.ConditionTypeDeviceAgentCompatible, Status: api.ConditionStatusFalse}}
			_, err := devStore.Create(ctx, orgId, &api.Device{
				Metadata: api.ObjectMeta{Name: lo.ToPtr(name), Annotations: lo.ToPtr(map[string]string{
					api.DeviceAnnotationAwaitingReconnect: "true", api.DeviceAnnotationRenderedVersion: version,
				})},
				Spec: &api.DeviceSpec{}, Status: &status,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			_, paused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, name, lo.ToPtr(version))
			Expect(err).NotTo(HaveOccurred())
			Expect(paused).To(BeFalse())
			device, err := devStore.Get(ctx, orgId, name)
			Expect(err).NotTo(HaveOccurred())
			Expect(device.Status.Updated).To(Equal(status.Updated))
			Expect(device.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
		})
		It("should return false when device has no awaiting reconnect annotation", func() {
			// Create a device without awaiting reconnect annotation
			deviceName := "no-awaiting-reconnect-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation - should return false
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse())

			// Verify device is unchanged
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			Expect(len(*updatedDevice.Metadata.Annotations)).To(Equal(0))
		})

		It("should return false when awaiting reconnect annotation is not 'true'", func() {
			// Create a device with awaiting reconnect annotation set to 'false'
			deviceName := "awaiting-reconnect-false-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "false",
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation - should return false
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse())

			// Verify device is unchanged
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			Expect((*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]).To(Equal("false"))
		})

		It("should remove awaiting reconnect annotation and set normal status when device version <= service version", func() {
			// Create a device with awaiting reconnect annotation and service version
			deviceName := "normal-reconnect-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "5", // Service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation with device version <= service version
			deviceReportedVersion := "3" // Lower than service version 5
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse())

			// Verify awaiting reconnect annotation was removed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			_, hasAwaitingReconnect := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Verify conflict paused annotation was not added
			_, hasConflictPaused := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
			Expect(hasConflictPaused).To(BeFalse())

			// Verify status was updated to normal
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
			Expect(updatedDevice.Status.Summary.Info).ToNot(BeNil())
			Expect(*updatedDevice.Status.Summary.Info).To(Equal("Device is up to date"))

			// Verify updated status was set to OutOfDate (device version 3 < service version 5)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to device reported version
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal(deviceReportedVersion))

			// Verify resource version was incremented
			Expect(updatedDevice.Metadata.ResourceVersion).ToNot(BeNil())
		})

		It("should remove awaiting reconnect annotation and add conflict paused when device version > service version", func() {
			// Create a device with awaiting reconnect annotation and service version
			deviceName := "conflict-paused-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "3", // Service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation with device version > service version
			deviceReportedVersion := "5" // Higher than service version 3
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeTrue())

			// Verify awaiting reconnect annotation was removed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			_, hasAwaitingReconnect := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Verify conflict paused annotation was added
			conflictPausedValue, hasConflictPaused := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
			Expect(hasConflictPaused).To(BeTrue())
			Expect(conflictPausedValue).To(Equal("true"))

			// Verify status was updated to conflict paused with detailed info
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusConflictPaused))
			Expect(updatedDevice.Status.Summary.Info).ToNot(BeNil())
			Expect(*updatedDevice.Status.Summary.Info).To(ContainSubstring("Device reconciliation is paused due to a state conflict"))
			Expect(*updatedDevice.Status.Summary.Info).To(ContainSubstring("device reported version 5 > device version known to service 3"))

			// Verify updated status was set to OutOfDate (device version 5 > service version 3)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to device reported version
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal(deviceReportedVersion))

			// Verify resource version was incremented
			Expect(updatedDevice.Metadata.ResourceVersion).ToNot(BeNil())
		})

		It("should handle nil device reported version gracefully", func() {
			// Create a device with awaiting reconnect annotation and service version
			deviceName := "nil-version-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "5", // Service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation with nil device reported version
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse()) // Should be false since device version (0) <= service version (5)

			// Verify awaiting reconnect annotation was removed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			_, hasAwaitingReconnect := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Verify status was updated to normal
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))

			// Verify updated status was set to OutOfDate (device version 0 < service version 5)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to "0" (default for nil)
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal("0"))
		})

		It("should handle empty device reported version gracefully", func() {
			// Create a device with awaiting reconnect annotation and service version
			deviceName := "empty-version-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "5", // Service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation with empty device reported version
			emptyVersion := ""
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &emptyVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse()) // Should be false since device version (0) <= service version (5)

			// Verify awaiting reconnect annotation was removed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			_, hasAwaitingReconnect := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Verify status was updated to normal
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))

			// Verify updated status was set to OutOfDate (device version 0 < service version 5)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to "0" (default for empty)
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal("0"))
		})

		It("should handle invalid device reported version gracefully", func() {
			// Create a device with awaiting reconnect annotation and service version
			deviceName := "invalid-version-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "5", // Service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation with invalid device reported version
			invalidVersion := "not-a-number"
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &invalidVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse()) // Should be false since device version (0) <= service version (5)

			// Verify awaiting reconnect annotation was removed
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			_, hasAwaitingReconnect := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Verify status was updated to normal
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))

			// Verify updated status was set to OutOfDate (device version 0 < service version 5)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to the original invalid value
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal("not-a-number"))
		})

		It("should handle missing service rendered version gracefully", func() {
			// Create a device with awaiting reconnect annotation but no service version
			deviceName := "no-service-version-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						// No DeviceAnnotationRenderedVersion
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation
			deviceReportedVersion := "5"
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeTrue()) // Should be true since device version (5) > service version (0)

			// Verify conflict paused annotation was added
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			conflictPausedValue, hasConflictPaused := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
			Expect(hasConflictPaused).To(BeTrue())
			Expect(conflictPausedValue).To(Equal("true"))

			// Verify status was updated to conflict paused
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusConflictPaused))
			Expect(updatedDevice.Status.Summary.Info).ToNot(BeNil())
			Expect(*updatedDevice.Status.Summary.Info).To(ContainSubstring("device reported version 5 > device version known to service 0"))

			// Verify updated status was set to OutOfDate (device version 5 > service version 0)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to device reported version
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal(deviceReportedVersion))
		})

		It("should handle invalid service rendered version gracefully", func() {
			// Create a device with awaiting reconnect annotation and invalid service version
			deviceName := "invalid-service-version-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "not-a-number", // Invalid service version
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation
			deviceReportedVersion := "5"
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeTrue()) // Should be true since device version (5) > service version (0)

			// Verify conflict paused annotation was added
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			conflictPausedValue, hasConflictPaused := (*updatedDevice.Metadata.Annotations)[api.DeviceAnnotationConflictPaused]
			Expect(hasConflictPaused).To(BeTrue())
			Expect(conflictPausedValue).To(Equal("true"))

			// Verify status was updated to conflict paused
			Expect(updatedDevice.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusConflictPaused))
			Expect(updatedDevice.Status.Summary.Info).ToNot(BeNil())
			Expect(*updatedDevice.Status.Summary.Info).To(ContainSubstring("device reported version 5 > device version known to service 0"))

			// Verify updated status was set to OutOfDate (device version 5 > service version 0)
			Expect(updatedDevice.Status.Updated.Status).To(Equal(api.DeviceUpdatedStatusOutOfDate))

			// Verify status.config.renderedVersion was updated to device reported version
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal(deviceReportedVersion))
		})

		It("should return error when device does not exist", func() {
			// Try to process awaiting reconnect annotation for non-existent device
			deviceName := "non-existent-device"
			deviceReportedVersion := "5"
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).To(HaveOccurred())
			Expect(wasConflictPaused).To(BeFalse())
		})

		It("should preserve existing annotations when processing", func() {
			// Create a device with awaiting reconnect annotation and other annotations
			deviceName := "preserve-annotations-device"
			device := &api.Device{
				Metadata: api.ObjectMeta{
					Name: lo.ToPtr(deviceName),
					Annotations: &map[string]string{
						api.DeviceAnnotationAwaitingReconnect: "true",
						api.DeviceAnnotationRenderedVersion:   "3",
						"custom-annotation":                   "custom-value",
						"another-annotation":                  "another-value",
					},
				},
				Spec: &api.DeviceSpec{
					Os: &api.DeviceOsSpec{Image: "test-image"},
				},
				Status: &api.DeviceStatus{
					Summary: api.DeviceSummaryStatus{
						Status: api.DeviceSummaryStatusAwaitingReconnect,
					},
				},
			}

			_, before, _, err := mutateCreateOrReplace(ctx, devStore, orgId, device)

			if callback != nil {

				callback(ctx, domain.DeviceKind, orgId, lo.FromPtr(device.Metadata.Name), before, nil, false, err)

			}
			Expect(err).ToNot(HaveOccurred())

			// Process awaiting reconnect annotation
			deviceReportedVersion := "5"
			_, wasConflictPaused, err := devStore.ProcessAwaitingReconnectAnnotation(ctx, orgId, deviceName, &deviceReportedVersion)
			Expect(err).ToNot(HaveOccurred())
			Expect(wasConflictPaused).To(BeTrue())

			// Verify awaiting reconnect annotation was removed but others preserved
			updatedDevice, err := devStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			Expect(updatedDevice.Metadata.Annotations).ToNot(BeNil())
			annotations := *updatedDevice.Metadata.Annotations

			// Awaiting reconnect should be removed
			_, hasAwaitingReconnect := annotations[api.DeviceAnnotationAwaitingReconnect]
			Expect(hasAwaitingReconnect).To(BeFalse())

			// Conflict paused should be added
			Expect(annotations[api.DeviceAnnotationConflictPaused]).To(Equal("true"))

			// Other annotations should be preserved
			Expect(annotations["custom-annotation"]).To(Equal("custom-value"))
			Expect(annotations["another-annotation"]).To(Equal("another-value"))
			Expect(annotations[api.DeviceAnnotationRenderedVersion]).To(Equal("3"))

			// Verify status.config.renderedVersion was updated to device reported version
			Expect(updatedDevice.Status.Config.RenderedVersion).To(Equal(deviceReportedVersion))
		})
	})
})

func createTestConfigProvider(contents string) (string, error) {
	provider := api.ConfigProviderSpec{}
	files := []api.FileSpec{
		{
			Content: contents,
		},
	}
	if err := provider.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{Inline: files}); err != nil {
		return "", err
	}

	providers := &[]api.ConfigProviderSpec{provider}
	providersBytes, err := json.Marshal(providers)
	if err != nil {
		return "", err
	}
	return string(providersBytes), nil
}

func setLastSeen(db *gorm.DB, orgId uuid.UUID, name string, lastSeen time.Time) {
	Expect(db.Model(&model.DeviceTimestamp{}).Where("org_id = ? AND name = ?", orgId, name).
		Update("last_seen", lastSeen).Error).ToNot(HaveOccurred())
}

var _ = Describe("DeviceStore Mutate WithTimestamp status integrity", func() {
	var (
		log      *logrus.Logger
		ctx      context.Context
		orgId    uuid.UUID
		devStore devicestore.Store
		cfg      *config.Config
		db       *gorm.DB
		dbName   string
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		devStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		organizationStore := organizationstore.NewOrganizationStore(db)
		orgId = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, organizationStore, orgId)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("When Mutate WithTimestamp runs UpdateServiceSideStatus it should keep Online summaries for a recently-seen device", func() {
		name := "live-device"
		status := api.NewDeviceStatus()
		status.Summary.Status = api.DeviceSummaryStatusOnline
		status.Summary.Info = lo.ToPtr("Device's system resources are healthy.")
		status.ApplicationsSummary.Status = api.ApplicationsSummaryStatusHealthy
		status.ApplicationsSummary.Info = lo.ToPtr("All application workloads are healthy.")
		status.Applications = []api.DeviceApplicationStatus{{
			Name:   "app1",
			Status: api.ApplicationStatusRunning,
		}}
		device := &api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     &api.DeviceSpec{},
			Status:   &status,
		}
		_, err := devStore.Create(ctx, orgId, device, nil)
		Expect(err).ToNot(HaveOccurred())
		setLastSeen(db, orgId, name, time.Now().UTC().Add(-time.Minute))

		_, _, _, err = devStore.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
			Expect(m.RequireExisting()).To(Succeed())
			Expect(m.Device.Status).ToNot(BeNil())
			Expect(m.Device.Status.LastSeen).ToNot(BeNil())
			m.Device.Spec = &api.DeviceSpec{Os: &api.DeviceOsSpec{Image: "new-image"}}
			_ = common.UpdateServiceSideStatus(ctx, orgId, m.Device, nil, log)
			return nil
		}, devicestore.WithTimestamp())
		Expect(err).ToNot(HaveOccurred())

		got, err := devStore.GetWithTimestamp(ctx, orgId, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.Status.Summary.Status).To(Equal(api.DeviceSummaryStatusOnline))
		Expect(got.Status.ApplicationsSummary.Status).To(Equal(api.ApplicationsSummaryStatusHealthy))
		Expect(got.Status.LastSeen).ToNot(BeNil())
	})

	It("When device_timestamps row is missing GetWithTimestamp should still return the device", func() {
		name := "orphan-ts-device"
		device := &api.Device{
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     &api.DeviceSpec{},
			Status:   lo.ToPtr(api.NewDeviceStatus()),
		}
		_, err := devStore.Create(ctx, orgId, device, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(db.Where("org_id = ? AND name = ?", orgId, name).Delete(&model.DeviceTimestamp{}).Error).ToNot(HaveOccurred())

		got, err := devStore.GetWithTimestamp(ctx, orgId, name)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).ToNot(BeNil())
		Expect(lo.FromPtr(got.Metadata.Name)).To(Equal(name))
		Expect(got.Status.LastSeen).To(BeNil())
	})
})
