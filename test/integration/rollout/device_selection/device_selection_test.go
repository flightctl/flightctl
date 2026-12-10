package device_selection

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/rollout/device_selection"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/pkg/reqid"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	chi "github.com/go-chi/chi/v5/middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var (
	suiteCtx      context.Context
	redisHost     string
	redisPort     uint
	redisPassword domain.SecureString
	redisCleanup  func()
)

func TestDeviceSelection(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Device selection suite")
}

var _ = BeforeSuite(func() {
	suiteCtx = testutil.InitSuiteTracerForGinkgo("Device selection suite")
	Expect(integrationstack.EnsureRunning(suiteCtx)).To(Succeed())

	var err error
	redisHost, redisPort, redisPassword, redisCleanup, err = testdb.CreateTestRedis(
		suiteCtx, flightlog.InitLogs())
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	if redisCleanup != nil {
		redisCleanup()
	}
})

var _ = Describe("Rollout batch sequence test", func() {
	const (
		FleetName = "myfleet"
	)
	var (
		ctx              context.Context
		log              *logrus.Logger
		dbName           string
		cfg              *config.Config
		fleetStore       fleetstore.Store
		deviceStore      devicestore.Store
		tvStore          templateversionstore.Store
		deviceSvc        deviceservice.Service
		fleetSvc         fleetservice.Service
		eventSvc         eventservice.Service
		tvName           string
		db               *gorm.DB
		ctrl             *gomock.Controller
		mockWorkerClient *worker_client.MockWorkerClient
	)

	percentageLimit := func(p api.Percentage) *api.Batch_Limit {
		ret := &api.Batch_Limit{}
		Expect(ret.FromPercentage(p)).ToNot(HaveOccurred())
		return ret
	}
	intLimit := func(i int) *api.Batch_Limit {
		ret := &api.Batch_Limit{}
		Expect(ret.FromBatchLimit1(i)).ToNot(HaveOccurred())
		return ret
	}

	setLastSuccessPercentage := func(fleetName string, percentage int64) {
		annotations := map[string]string{
			api.FleetAnnotationLastBatchCompletionReport: fmt.Sprintf(`{"successPercentage":%d}`, percentage),
		}
		_, _, err := fleetStore.UpdateAnnotations(ctx, store.NullOrgId, fleetName, annotations, nil)
		Expect(err).ToNot(HaveOccurred())
	}
	setAutomaticApproval := func(fleetName string) {
		annotations := map[string]string{
			api.FleetAnnotationRolloutApprovalMethod: "automatic",
		}
		_, _, err := fleetStore.UpdateAnnotations(ctx, store.NullOrgId, fleetName, annotations, nil)
		Expect(err).ToNot(HaveOccurred())
	}
	rolloutDeviceSelection := func(b api.BatchSequence) *api.RolloutDeviceSelection {
		ret := &api.RolloutDeviceSelection{}
		Expect(ret.FromBatchSequence(b)).ToNot(HaveOccurred())
		return ret
	}
	createTestFleetWithThreshold := func(name string, b api.BatchSequence, threshold *api.Percentage) *api.Fleet {

		fleet := &api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr(name),
			},
			Spec: api.FleetSpec{
				RolloutPolicy: &api.RolloutPolicy{
					DeviceSelection:  rolloutDeviceSelection(b),
					SuccessThreshold: threshold,
				},
			},
		}

		f, err := fleetStore.Create(ctx, store.NullOrgId, fleet)
		Expect(err).ToNot(HaveOccurred())
		return f
	}

	createTestFleet := func(name string, b api.BatchSequence) *api.Fleet {
		return createTestFleetWithThreshold(name, b, nil)
	}

	createTestTemplateVersion := func(ownerName string) {
		templateVersion := api.TemplateVersion{
			Metadata: api.ObjectMeta{
				Name:  util.TimeStampStringPtr(),
				Owner: util.SetResourceOwner(api.FleetKind, ownerName),
			},
			Spec:   api.TemplateVersionSpec{Fleet: ownerName},
			Status: &api.TemplateVersionStatus{},
		}
		tv, err := tvStore.Create(ctx, store.NullOrgId, &templateVersion)
		Expect(err).ToNot(HaveOccurred())
		tvName = *tv.Metadata.Name
		annotations := map[string]string{
			api.FleetAnnotationTemplateVersion: *tv.Metadata.Name,
		}
		_, _, err = fleetStore.UpdateAnnotations(ctx, store.NullOrgId, FleetName, annotations, nil)
		Expect(err).ToNot(HaveOccurred())
	}
	updateDeviceLabels := func(device *api.Device, labels map[string]string) {
		device.Metadata.Labels = &labels
		_, _, _, err := deviceStore.Mutate(ctx, store.NullOrgId, lo.FromPtr(device.Metadata.Name), nil, func(m *devicestore.DeviceMutation) error {
			if err := m.RequireExisting(); err != nil {
				return err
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
		Expect(err).ToNot(HaveOccurred())
	}
	setLongOneTimeWindow := func(deviceName string) *api.DeviceUpdatePolicySpec {
		windowStart := time.Now().UTC().Add(-time.Minute)
		policy := &api.DeviceUpdatePolicySpec{
			UpdateSchedule: &api.UpdateSchedule{
				TimeZone: lo.ToPtr(api.TimeZone("UTC")),
				OneTimeWindows: lo.ToPtr([]api.OneTimeWindow{{
					Date:               windowStart.Format("2006-01-02"),
					StartTime:          windowStart.Format("15:04"),
					StartGraceDuration: "1h",
				}}),
			},
		}
		_, _, _, err := deviceStore.Mutate(ctx, store.NullOrgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
			if err := m.RequireExisting(); err != nil {
				return err
			}
			m.Device.Spec = &api.DeviceSpec{UpdatePolicy: policy}
			return nil
		})
		Expect(err).ToNot(HaveOccurred())
		return policy
	}
	setRolledOut := func(deviceName string) {
		annotations := map[string]string{
			api.DeviceAnnotationTemplateVersion: tvName,
		}
		err := deviceStore.UpdateAnnotations(ctx, store.NullOrgId, deviceName, annotations, nil)
		Expect(err).ToNot(HaveOccurred())
	}

	setRendered := func(deviceName string, renderedUpdatePolicy *api.DeviceUpdatePolicySpec) {
		annotations := map[string]string{
			api.DeviceAnnotationRenderedTemplateVersion: tvName,
			api.DeviceAnnotationRenderedVersion:         "5",
		}
		err := deviceStore.UpdateAnnotations(ctx, store.NullOrgId, deviceName, annotations, nil)
		Expect(err).ToNot(HaveOccurred())
		updates := map[string]any{"render_timestamp": time.Now()}
		if renderedUpdatePolicy != nil {
			updates["rendered_update_policy"] = model.MakeJSONField(renderedUpdatePolicy)
		}
		Expect(db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ? and name = ?", store.NullOrgId, deviceName).Updates(updates).Error).ToNot(HaveOccurred())
	}

	setRenderTimestamp := func(deviceName string, durationDelta time.Duration) {
		timeToSet := time.Now().Add(-durationDelta)
		Expect(db.WithContext(ctx).Model(&model.Device{}).Where("org_id = ? and name = ?", store.NullOrgId, deviceName).Update("render_timestamp", timeToSet).Error).ToNot(HaveOccurred())
	}

	setRenderedVersion := func(deviceName string) {
		Expect(db.WithContext(ctx).Model(&model.Device{}).Where("name = ?", deviceName).Update("status",
			gorm.Expr(`jsonb_set(status, '{config,renderedVersion}', '"5"')`)).Error).ToNot(HaveOccurred())
	}

	setFailed := func(deviceName string) {
		device, err := deviceStore.Get(ctx, store.NullOrgId, deviceName)
		Expect(err).ToNot(HaveOccurred())
		var condition *api.Condition
		for i := range device.Status.Conditions {
			c := &device.Status.Conditions[i]
			if c.Type == api.ConditionTypeDeviceUpdating {
				condition = c
				break
			}
		}
		if condition == nil {
			device.Status.Conditions = append(device.Status.Conditions, api.Condition{
				Type: api.ConditionTypeDeviceUpdating,
			})
			condition = &device.Status.Conditions[len(device.Status.Conditions)-1]
		}
		condition.Reason = "Error"
		_, _, err = deviceStore.UpdateStatus(ctx, store.NullOrgId, device, nil)
		Expect(err).ToNot(HaveOccurred())
	}

	var (
		singleElementBatchSequence = api.BatchSequence{
			Sequence: &[]api.Batch{
				{
					Limit: percentageLimit("100%"),
				},
			},
		}
		batchSequenceWithSelection = api.BatchSequence{
			Sequence: &[]api.Batch{
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: intLimit(1),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: percentageLimit("50%"),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-3",
							"label-2": "value-2",
						},
					},
				},
				{
					Limit: percentageLimit("100%"),
				},
			},
		}
		incompleteBatchSequenceWithSelection = api.BatchSequence{
			Sequence: &[]api.Batch{
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: intLimit(1),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: percentageLimit("50%"),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-3",
							"label-2": "value-2",
						},
					},
				},
				{
					Limit: percentageLimit("80%"),
				},
			},
		}
		batchSequenceWithAbsoluteLimit = api.BatchSequence{
			Sequence: &[]api.Batch{
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: intLimit(1),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-1",
							"label-2": "value-2",
						},
					},
					Limit: intLimit(1),
				},
				{
					Selector: &api.LabelSelector{
						MatchLabels: &map[string]string{
							"label-1": "value-3",
							"label-2": "value-2",
						},
					},
				},
				{
					Limit: intLimit(1),
				},
			},
		}
		labels1 = map[string]string{
			"label-1": "value-1",
			"label-2": "value-2",
		}
		labels2 = map[string]string{
			"label-1": "value-3",
			"label-2": "value-2",
		}
	)

	setLabels := func(labels []map[string]string, numToSet []int) {
		Expect(labels).To(HaveLen(len(numToSet)))
		devices, err := deviceStore.List(ctx, store.NullOrgId, devicestore.DeviceListParams{})
		Expect(err).ToNot(HaveOccurred())
		Expect(len(devices.Items)).To(BeNumerically(">=", lo.Sum(numToSet)))
		offset := 0
		for i := 0; i != len(labels); i++ {
			for j := range devices.Items[offset : offset+numToSet[i]] {
				updateDeviceLabels(&devices.Items[j+offset], labels[i])
			}
			offset += numToSet[i]
		}
	}

	processBatch := func(selector device_selection.RolloutDeviceSelector, numDevices int, expectedLabels map[string]string) device_selection.Selection {
		Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
		Expect(selector.Advance(ctx)).ToNot(HaveOccurred())
		selection, err := selector.CurrentSelection(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(selection.IsRolledOut(ctx)).To(Equal(numDevices == 0))
		Expect(selection.IsComplete(ctx)).To(Equal(numDevices == 0))
		devices, err := selection.Devices(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(devices.Items).To(HaveLen(numDevices))
		if expectedLabels != nil {
			for _, d := range devices.Items {
				Expect(lo.FromPtr(d.Metadata.Labels)).To(Equal(expectedLabels))
			}
		}
		for _, d := range devices.Items {
			setRolledOut(lo.FromPtr(d.Metadata.Name))
		}
		Expect(selection.IsRolledOut(ctx)).To(BeTrue())
		return selection
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		ctx = util.WithOrganizationID(ctx, store.NullOrgId)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		fleetStore = fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		deviceStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		tvStore = templateversionstore.NewTemplateVersionStore(db, log.WithField("pkg", "templateversion-store"))
		newFleetStore := fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		newDeviceStore := devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		eventStore := eventstore.NewEventStore(db, log.WithField("pkg", "event-store"))
		ctrl = gomock.NewController(GinkgoT())
		mockWorkerClient = worker_client.NewMockWorkerClient(ctrl)
		publisher := queues.NewMockQueueProducer(ctrl)
		publisher.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		kvStore, err := kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).ToNot(HaveOccurred())
		eventsSvc := events.NewServiceHandler(eventStore, mockWorkerClient, log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(newDeviceStore, nil, newFleetStore, eventsSvc, kvStore, "", log)
		fleetSvc = fleetservice.NewServiceHandler(newFleetStore, nil, eventsSvc, log)
		eventSvc = eventservice.NewServiceHandler(eventStore, eventsSvc)
	})
	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
		ctrl.Finish()
	})
	Context("device selection", func() {

		initTestWithThreshold := func(sequence api.BatchSequence, numDevices int, updateTimeout *api.Duration, threshold *api.Percentage) device_selection.RolloutDeviceSelector {
			fleet := createTestFleetWithThreshold(FleetName, sequence, threshold)
			createTestTemplateVersion(FleetName)
			if numDevices > 0 {
				testutil.CreateTestDevices(ctx, numDevices, deviceStore, store.NullOrgId, util.SetResourceOwner(api.FleetKind, FleetName), false)
				devices, err := deviceStore.List(ctx, store.NullOrgId, devicestore.DeviceListParams{})
				Expect(err).ToNot(HaveOccurred())
				for i := range devices.Items {
					device := &devices.Items[i]
					device.Status.Summary.Status = "Online"
					_, _, err = deviceStore.UpdateStatus(ctx, store.NullOrgId, device, nil)
					Expect(err).ToNot(HaveOccurred())
				}
			}
			selector, err := device_selection.NewRolloutDeviceSelector(fleet.Spec.RolloutPolicy.DeviceSelection, updateTimeout, deviceSvc, fleetSvc, store.NullOrgId, fleet, tvName, log)
			Expect(err).ToNot(HaveOccurred())
			return selector
		}

		initTest := func(sequence api.BatchSequence, numDevices int, updateTimeout *api.Duration) device_selection.RolloutDeviceSelector {
			return initTestWithThreshold(sequence, numDevices, updateTimeout, nil)
		}

		setSelected := func(deviceName string) {
			annotations := map[string]string{
				api.DeviceAnnotationSelectedForRollout: "",
			}
			err := deviceStore.UpdateAnnotations(ctx, store.NullOrgId, deviceName, annotations, nil)
			Expect(err).ToNot(HaveOccurred())
		}

		It("single batch - no devices", func() {
			selector := initTest(singleElementBatchSequence, 0, nil)
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeFalse())
		})

		It("single batch - with devices", func() {
			selector := initTest(singleElementBatchSequence, 3, nil)
			processBatch(selector, 3, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeFalse())
		})

		It("multiple batches - with devices and label selector", func() {
			selector := initTest(batchSequenceWithSelection, 6, nil)
			setLabels([]map[string]string{labels1, labels2}, []int{4, 1})
			processBatch(selector, 1, labels1)
			processBatch(selector, 1, labels1)
			processBatch(selector, 1, labels2)
			processBatch(selector, 3, nil)
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			processBatch(selector, 0, nil)
			Expect(selector.HasMoreSelections(ctx)).To(BeFalse())
		})
		It("update timeout remains independent of a long device policy window", func() {
			selector := initTest(singleElementBatchSequence, 6, lo.ToPtr("20s"))
			Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
			Expect(selector.Advance(ctx)).ToNot(HaveOccurred())
			selection, err := selector.CurrentSelection(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(selection.IsRolledOut(ctx)).To(Equal(false))
			Expect(selection.IsComplete(ctx)).To(Equal(false))
			devices, err := selection.Devices(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(devices.Items).To(HaveLen(6))
			for _, d := range devices.Items {
				longPolicy := setLongOneTimeWindow(lo.FromPtr(d.Metadata.Name))
				setRolledOut(lo.FromPtr(d.Metadata.Name))
				setRendered(lo.FromPtr(d.Metadata.Name), longPolicy)
			}
			Expect(selection.IsRolledOut(ctx)).To(Equal(true))
			Expect(selection.IsComplete(ctx)).To(Equal(false))
			for _, d := range devices.Items {
				setRenderTimestamp(lo.FromPtr(d.Metadata.Name), 20*time.Second)
			}
			Expect(selection.IsRolledOut(ctx)).To(Equal(true))
			Expect(selection.IsComplete(ctx)).To(Equal(true))
			Expect(selection.SetCompletionReport(ctx)).To(Succeed())
			fleet, err := fleetStore.Get(ctx, store.NullOrgId, FleetName)
			Expect(err).ToNot(HaveOccurred())
			var report api.RolloutBatchCompletionReport
			reportData, exists := util.GetFromMap(lo.FromPtr(fleet.Metadata.Annotations), api.FleetAnnotationLastBatchCompletionReport)
			Expect(exists).To(BeTrue())
			Expect(json.Unmarshal([]byte(reportData), &report)).To(Succeed())
			Expect(report.Total).To(Equal(int64(6)))
			Expect(report.Successful).To(Equal(int64(0)))
			Expect(report.TimedOut).To(Equal(int64(6)))
		})
		DescribeTable("may approve automatically",
			func(lastSuccessPercentage int, automaticApproval bool, threshold *string, expectedMayApprove bool) {
				selector := initTestWithThreshold(singleElementBatchSequence, 1, lo.ToPtr("20s"), threshold)
				Expect(selector.HasMoreSelections(ctx)).To(BeTrue())
				Expect(selector.Advance(ctx)).ToNot(HaveOccurred())
				setLastSuccessPercentage(FleetName, int64(lastSuccessPercentage))
				if automaticApproval {
					setAutomaticApproval(FleetName)
				}
				selection, err := selector.CurrentSelection(ctx)
				Expect(err).ToNot(HaveOccurred())
				mayApprove, err := selection.MayApproveAutomatically()
				Expect(err).ToNot(HaveOccurred())
				Expect(mayApprove).To(Equal(expectedMayApprove))
			},
			Entry("approval not automatic", 100, false, nil, false),
			Entry("approval is automatic", 100, true, nil, true),
			Entry("approval is automatic - last success percentage below 90", 89, true, nil, false),
			Entry("approval is automatic - last success percentage below 90, threshold below success percentage", 89, true, lo.ToPtr("88%"), true),
		)

		type Bounds struct {
			start  int
			length int
		}

		bnds := func(vals ...int) *Bounds {
			switch len(vals) {
			case 0:
				return nil
			case 1:
				return &Bounds{
					start:  0,
					length: vals[0],
				}
			case 2:
				return &Bounds{
					start:  vals[0],
					length: vals[1],
				}
			default:
				Fail(fmt.Sprintf("Invalid bounds length %d", len(vals)))
			}
			return nil
		}

		lowerBound := func(b *Bounds) int {
			if b == nil {
				return 0
			}
			return b.start
		}
		upperBound := func(b *Bounds) int {
			if b == nil {
				return 0
			}
			return b.start + b.length
		}

		setupCompletion := func(numDevices int, selected, rolledOut, rendered, renderedVersion, failed, timedOut *Bounds) device_selection.RolloutDeviceSelector {
			selector := initTest(singleElementBatchSequence, numDevices, lo.ToPtr("20h"))
			var devices []*model.Device
			Expect(db.WithContext(ctx).Find(&devices).Error).ToNot(HaveOccurred())
			Expect(devices).To(HaveLen(numDevices))
			applyRange := func(b *Bounds, f func(name string)) {
				Expect(numDevices).To(BeNumerically(">=", upperBound(b)))
				for i := lowerBound(b); i != upperBound(b); i++ {
					f(devices[i].Name)
				}

			}
			applyRange(selected, setSelected)
			applyRange(rolledOut, setRolledOut)
			applyRange(rendered, func(name string) { setRendered(name, nil) })
			applyRange(renderedVersion, setRenderedVersion)
			applyRange(failed, setFailed)
			applyRange(timedOut, func(name string) { setRenderTimestamp(name, 21*time.Hour) })
			return selector
		}

		DescribeTable("batch completion",
			func(numDevices int, selected, rolledOut, rendered, renderedVersion, failed, timedOut *Bounds, expectedCompletion bool) {
				selector := setupCompletion(numDevices, selected, rolledOut, rendered, renderedVersion, failed, timedOut)
				selection, err := selector.CurrentSelection(ctx)
				Expect(err).ToNot(HaveOccurred())
				isComplete, err := selection.IsComplete(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(isComplete).To(Equal(expectedCompletion))
			},
			Entry("no devices", 0, nil, nil, nil, nil, nil, nil, true),
			Entry("no selected device", 1, nil, nil, nil, nil, nil, nil, true),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - 1 incomplete", 10, bnds(6), bnds(6), bnds(6), bnds(2), bnds(2, 2), bnds(4, 1), false),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - all complete", 10, bnds(6), bnds(6), bnds(6), bnds(2), bnds(2, 2), bnds(4, 2), true),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - one complete out of selected range", 10, bnds(6), bnds(7), bnds(7), bnds(2), bnds(2, 2), bnds(5, 2), false),
		)
		DescribeTable("success percentage",
			func(numDevices int, selected, rolledOut, rendered, renderedVersion, failed, timedOut *Bounds, expectedSuccessPercentage int) {
				selector := setupCompletion(numDevices, selected, rolledOut, rendered, renderedVersion, failed, timedOut)
				selection, err := selector.CurrentSelection(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(selection.SetCompletionReport(ctx)).ToNot(HaveOccurred())
				fleet, err := fleetStore.Get(ctx, store.NullOrgId, FleetName)
				Expect(err).ToNot(HaveOccurred())
				val, exists := util.GetFromMap(lo.FromPtr(fleet.Metadata.Annotations), api.FleetAnnotationLastBatchCompletionReport)
				Expect(exists).To(Equal(selected != nil && selected.length > 0))
				if exists {
					var report api.RolloutBatchCompletionReport
					Expect(json.Unmarshal([]byte(val), &report)).ToNot(HaveOccurred())
					Expect(report.SuccessPercentage).To(Equal(int64(expectedSuccessPercentage)))
				}
			},
			Entry("no devices", 0, nil, nil, nil, nil, nil, nil, 100),
			Entry("no selected device", 1, nil, nil, nil, nil, nil, nil, 100),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - 1 incomplete", 10, bnds(6), bnds(6), bnds(6), bnds(2), bnds(2, 2), bnds(4, 1), 33),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - all complete", 10, bnds(6), bnds(6), bnds(6), bnds(2), bnds(2, 2), bnds(4, 2), 33),
			Entry("multiple devices some selected devices with template version and mixed completion reasons - one complete out of selected range", 10, bnds(6), bnds(7), bnds(7), bnds(2), bnds(2, 2), bnds(5, 2), 33),
		)

		setFirmwareState := func(deviceName string, firmware *api.FirmwareSpec, reported *api.FirmwareStatus) {
			_, _, _, err := deviceStore.Mutate(ctx, store.NullOrgId, deviceName, nil, func(m *devicestore.DeviceMutation) error {
				if err := m.RequireExisting(); err != nil {
					return err
				}
				spec := lo.FromPtr(m.Device.Spec)
				spec.Firmware = firmware
				m.Device.Spec = &spec
				m.Device.Status.Firmware = reported
				return nil
			})
			Expect(err).ToNot(HaveOccurred())
		}
		lastCompletionReport := func() api.RolloutBatchCompletionReport {
			fleet, err := fleetStore.Get(ctx, store.NullOrgId, FleetName)
			Expect(err).ToNot(HaveOccurred())
			val, exists := util.GetFromMap(lo.FromPtr(fleet.Metadata.Annotations), api.FleetAnnotationLastBatchCompletionReport)
			Expect(exists).To(BeTrue())
			var report api.RolloutBatchCompletionReport
			Expect(json.Unmarshal([]byte(val), &report)).To(Succeed())
			return report
		}
		completionFirmware := &api.FirmwareSpec{
			Profile:    "board-a",
			Updater:    api.FirmwareUpdaterSpec{Name: "vendor-updater", Version: "1.0.0", Config: map[string]interface{}{}},
			Components: []api.FirmwareComponentSpec{{Name: "bios", Version: api.FirmwareVersionConstraints{Exact: lo.ToPtr("2.0")}}},
			Overlays:   []api.FirmwareOverlaySpec{},
		}
		completionAttempt := func(phase api.FirmwareAttemptPhase) *api.FirmwareStatus {
			return &api.FirmwareStatus{
				Support:    &api.FirmwareSupportStatus{ApiVersion: 1, Updaters: []api.FirmwareSupportedUpdater{}},
				Components: []api.FirmwareComponentStatus{},
				Attempt:    &api.FirmwareAttemptStatus{Id: "attempt-1", Phase: phase, Recovery: []api.FirmwareRecoveryAction{}},
			}
		}

		DescribeTable("batch completion of a device with firmware state",
			func(firmware *api.FirmwareSpec, reported *api.FirmwareStatus, held bool) {
				selector := setupCompletion(3, bnds(3), bnds(3), bnds(3), bnds(3), nil, nil)
				selection, err := selector.CurrentSelection(ctx)
				Expect(err).ToNot(HaveOccurred())
				var devices []*model.Device
				Expect(db.WithContext(ctx).Order("name").Find(&devices).Error).ToNot(HaveOccurred())
				name := devices[0].Name
				setFirmwareState(name, firmware, reported)
				before, err := deviceStore.Get(ctx, store.NullOrgId, name)
				Expect(err).ToNot(HaveOccurred())
				successful := int64(lo.Ternary(held, 2, 3))

				for range 2 {
					isComplete, err := selection.IsComplete(ctx)
					Expect(err).ToNot(HaveOccurred())
					Expect(isComplete).To(Equal(!held), "a held device stays pending in its batch")
					Expect(selection.SetCompletionReport(ctx)).To(Succeed())
					report := lastCompletionReport()
					Expect(report.Total).To(Equal(int64(3)), "a held device stays in the batch total")
					Expect(report.Successful).To(Equal(successful))
				}
				after, err := deviceStore.Get(ctx, store.NullOrgId, name)
				Expect(err).ToNot(HaveOccurred())
				Expect(after.Metadata.ResourceVersion).To(Equal(before.Metadata.ResourceVersion))

				By("after the update timeout a held device counts as timed out, never as successful")
				setRenderTimestamp(name, 21*time.Hour)
				isComplete, err := selection.IsComplete(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(isComplete).To(BeTrue())
				Expect(selection.SetCompletionReport(ctx)).To(Succeed())
				report := lastCompletionReport()
				Expect(report.Successful).To(Equal(successful))
				Expect(report.TimedOut).To(Equal(int64(lo.Ternary(held, 1, 0))))
			},
			Entry("desired firmware", completionFirmware, nil, true),
			Entry("firmware withdrawn while an attempt is outstanding", nil, completionAttempt(api.FirmwareAttemptPhaseStaging), true),
			Entry("an attempt in an unknown phase", nil, completionAttempt("Mystery"), true),
			Entry("an attempt without a phase", nil, completionAttempt(""), true),
			Entry("only a succeeded attempt", nil, completionAttempt(api.FirmwareAttemptPhaseSucceeded), false),
			Entry("only a failed attempt", nil, completionAttempt(api.FirmwareAttemptPhaseFailed), false),
			Entry("only a canceled attempt", nil, completionAttempt(api.FirmwareAttemptPhaseCanceled), false),
			Entry("no firmware state", nil, nil, false),
		)

		It("When a device with desired firmware has not rendered the template version it should stay pending after the update timeout", func() {
			selector := setupCompletion(3, bnds(3), bnds(3), bnds(1, 2), bnds(1, 2), nil, nil)
			selection, err := selector.CurrentSelection(ctx)
			Expect(err).ToNot(HaveOccurred())
			devices, err := deviceStore.List(ctx, store.NullOrgId, devicestore.DeviceListParams{})
			Expect(err).ToNot(HaveOccurred())
			unrendered, found := lo.Find(devices.Items, func(d api.Device) bool {
				return !lo.HasKey(lo.FromPtr(d.Metadata.Annotations), api.DeviceAnnotationRenderedTemplateVersion)
			})
			Expect(found).To(BeTrue())
			setFirmwareState(lo.FromPtr(unrendered.Metadata.Name), completionFirmware, nil)
			setRenderTimestamp(lo.FromPtr(unrendered.Metadata.Name), 21*time.Hour)

			isComplete, err := selection.IsComplete(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(isComplete).To(BeFalse())
			Expect(selection.SetCompletionReport(ctx)).To(Succeed())
			report := lastCompletionReport()
			Expect(report.Total).To(Equal(int64(3)))
			Expect(report.Successful).To(Equal(int64(2)))
			Expect(report.TimedOut).To(BeZero())
		})
	})
	Context("reconciler", func() {
		BeforeEach(func() {
			// Add middleware context values to match what the reconciler passes
			requestID := reqid.NextRequestID()
			ctx = context.WithValue(ctx, chi.RequestIDKey, requestID)
		})
		initFleet := func(name string, sequence api.BatchSequence, numDevices int, withTemplateVersion bool) {
			_ = createTestFleet(name, sequence)
			if withTemplateVersion {
				createTestTemplateVersion(name)
			}
			if numDevices > 0 {
				testutil.CreateTestDevices(ctx, numDevices, deviceStore, store.NullOrgId, util.SetResourceOwner(api.FleetKind, name), false)
				devices, err := deviceStore.List(ctx, store.NullOrgId, devicestore.DeviceListParams{})
				Expect(err).ToNot(HaveOccurred())
				for i := range devices.Items {
					d := devices.Items[i]
					d.Status.Summary.Status = "Online"
					_, _, err = deviceStore.UpdateStatus(ctx, store.NullOrgId, &d, nil)
					Expect(err).ToNot(HaveOccurred())
				}
			}
		}

		setDevicesComplete := func(fleetName, tvName string) {
			devices, err := deviceStore.List(ctx, store.NullOrgId, devicestore.DeviceListParams{
				ListParams: store.ListParams{
					AnnotationSelector: selector.NewAnnotationSelectorOrDie(api.MatchExpression{
						Key:      api.DeviceAnnotationSelectedForRollout,
						Operator: api.Exists,
					}.String()),
					FieldSelector: selector.NewFieldSelectorFromMapOrDie(map[string]string{"metadata.owner": util.ResourceOwner(api.FleetKind, fleetName)}),
				},
			})
			Expect(err).ToNot(HaveOccurred())
			for i := range devices.Items {
				d := devices.Items[i]
				renderedVersion := "5"
				annotations := map[string]string{
					api.DeviceAnnotationTemplateVersion:         tvName,
					api.DeviceAnnotationRenderedTemplateVersion: tvName,
					api.DeviceAnnotationRenderedVersion:         renderedVersion,
				}
				err = deviceStore.UpdateAnnotations(ctx, store.NullOrgId, lo.FromPtr(d.Metadata.Name), annotations, nil)
				Expect(err).ToNot(HaveOccurred())
				d.Status.Config.RenderedVersion = renderedVersion
				_, _, err = deviceStore.UpdateStatus(ctx, store.NullOrgId, &d, nil)
				Expect(err).ToNot(HaveOccurred())
			}
		}
		getBatchLocation := func(fleetName string) int {
			fleet, err := fleetStore.Get(ctx, store.NullOrgId, fleetName)
			Expect(err).ToNot(HaveOccurred())
			m := lo.FromPtr(fleet.Metadata.Annotations)
			if m == nil {
				return -1
			}
			ann, exists := m[api.FleetAnnotationBatchNumber]
			if !exists {
				return -1
			}
			i, err := strconv.ParseInt(ann, 10, 64)
			Expect(err).ToNot(HaveOccurred())
			return int(i)
		}

		It("single fleet - no devices", func() {
			initFleet(FleetName, batchSequenceWithSelection, 0, false)
			reconciler := device_selection.NewReconciler(deviceSvc, fleetSvc, eventSvc, log)
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(-1))
		})
		It("single fleet - single device", func() {
			initFleet(FleetName, batchSequenceWithSelection, 1, false)
			reconciler := device_selection.NewReconciler(deviceSvc, fleetSvc, eventSvc, log)
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(-1))
		})
		It("single fleet with template version - single device", func() {
			initFleet(FleetName, batchSequenceWithSelection, 1, true)
			reconciler := device_selection.NewReconciler(deviceSvc, fleetSvc, eventSvc, log)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(3))
			setDevicesComplete(FleetName, tvName)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(5))
		})
		It("single fleet with template version - multiple devices", func() {
			initFleet(FleetName, incompleteBatchSequenceWithSelection, 10, true)
			setLabels([]map[string]string{labels1, labels2}, []int{4, 1})
			reconciler := device_selection.NewReconciler(deviceSvc, fleetSvc, eventSvc, log)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(0))
			setDevicesComplete(FleetName, tvName)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(1))
			setDevicesComplete(FleetName, tvName)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(2))
			setDevicesComplete(FleetName, tvName)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(3))
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(3))
			setDevicesComplete(FleetName, tvName)
			mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(4))
			setDevicesComplete(FleetName, tvName)
			reconciler.Reconcile(ctx, store.NullOrgId)
			Expect(getBatchLocation(FleetName)).To(Equal(5))
		})
		Context("definition updated", func() {
			updateDefinition := func(definition *api.RolloutDeviceSelection) {
				fleet, err := fleetStore.Get(ctx, store.NullOrgId, FleetName)
				Expect(err).ToNot(HaveOccurred())
				if fleet.Spec.RolloutPolicy == nil {
					fleet.Spec.RolloutPolicy = &api.RolloutPolicy{}
				}
				fleet.Spec.RolloutPolicy.DeviceSelection = definition
				_, _, _, err = fleetStore.Mutate(ctx, store.NullOrgId, lo.FromPtr(fleet.Metadata.Name), nil, func(m *fleetstore.FleetMutation) error {
					if err := m.RequireExisting(); err != nil {
						return err
					}
					current := m.Fleet
					current.Spec = fleet.Spec
					if fleet.Status != nil {
						current.Status = fleet.Status
					}
					store.ApplyObjectMetaUpdate(&current.Metadata, &fleet.Metadata, nil)
					return nil
				})
				Expect(err).ToNot(HaveOccurred())
			}
			fromBatchSequence := func(b api.BatchSequence) *api.RolloutDeviceSelection {
				var ret api.RolloutDeviceSelection
				Expect(ret.FromBatchSequence(b)).ToNot(HaveOccurred())
				return &ret
			}
			checkFleetAnnotations := func(expected bool) {
				fleet, err := fleetStore.Get(ctx, store.NullOrgId, FleetName)
				Expect(err).ToNot(HaveOccurred())
				fleetAnnotations := []string{
					api.FleetAnnotationBatchNumber,
					api.FleetAnnotationLastBatchCompletionReport,
					api.FleetAnnotationRolloutApproved,
					api.FleetAnnotationRolloutApprovalMethod,
					api.FleetAnnotationDeployingTemplateVersion,
					api.FleetAnnotationDeviceSelectionConfigDigest,
				}
				Expect(lo.NoneBy(fleetAnnotations, func(ann string) bool {
					return lo.HasKey(lo.CoalesceMapOrEmpty(lo.FromPtr(fleet.Metadata.Annotations)), ann)
				})).To(Equal(expected))
			}
			It("device selection definition updated", func() {
				initFleet(FleetName, incompleteBatchSequenceWithSelection, 10, true)
				setLabels([]map[string]string{labels1, labels2}, []int{4, 1})
				reconciler := device_selection.NewReconciler(deviceSvc, fleetSvc, eventSvc, log)
				mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				checkFleetAnnotations(true)
				reconciler.Reconcile(ctx, store.NullOrgId)
				Expect(getBatchLocation(FleetName)).To(Equal(0))
				setDevicesComplete(FleetName, tvName)
				mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				checkFleetAnnotations(false)
				reconciler.Reconcile(ctx, store.NullOrgId)
				Expect(getBatchLocation(FleetName)).To(Equal(1))
				updateDefinition(fromBatchSequence(batchSequenceWithAbsoluteLimit))
				mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				checkFleetAnnotations(false)
				reconciler.Reconcile(ctx, store.NullOrgId)
				Expect(getBatchLocation(FleetName)).To(Equal(0))
				setDevicesComplete(FleetName, tvName)
				mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				checkFleetAnnotations(false)
				reconciler.Reconcile(ctx, store.NullOrgId)
				Expect(getBatchLocation(FleetName)).To(Equal(1))
				checkFleetAnnotations(false)
				updateDefinition(nil)
				mockWorkerClient.EXPECT().EmitEvent(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
				reconciler.Reconcile(ctx, store.NullOrgId)
				checkFleetAnnotations(true)
			})
		})
	})
})
