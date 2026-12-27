package tasks_test

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/flightctl/flightctl/internal/worker_client"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

const (
	// osGuardHelperForm is the guard the forward migration writes.
	osGuardHelperForm = "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}"
	// osGuardPredicateForm is the guard an undo leaves behind.
	osGuardPredicateForm = `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`
)

// osGuardFixture is a real database, fleet service and checkpoint service, so
// that a rollback is exercised through the same writes the service performs.
type osGuardFixture struct {
	ctx           context.Context
	orgID         uuid.UUID
	log           *logrus.Logger
	cfg           *config.Config
	db            *gorm.DB
	dbName        string
	fleetSvc      fleetservice.Service
	checkpointSvc checkpointservice.Service
	baseConfig    packagemode.PackageModeTemplateMigrationConfig
}

// newOsGuardFixture registers the setup and teardown for one spec tree.
func newOsGuardFixture() *osGuardFixture {
	f := &osGuardFixture{}

	BeforeEach(func() {
		f.ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		f.orgID = store.NullOrgId
		f.log = flightlog.InitLogs()
		var err error
		f.cfg, f.dbName, f.db, err = testdb.CreateTestDB(f.ctx, f.log, "", store.InitDBForTest)
		Expect(err).NotTo(HaveOccurred())

		cpStore := checkpointstore.NewCheckpointStore(f.db, f.log.WithField("pkg", "checkpoint-store"))
		Expect(cpStore.InitialMigration(f.ctx)).To(Succeed())

		ctrl := gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		eventsSvc := events.NewServiceHandler(
			eventstore.NewEventStore(f.db, f.log.WithField("pkg", "event-store")),
			worker_client.NewWorkerClient(producer, f.log), f.log)

		f.fleetSvc = fleetservice.NewServiceHandler(
			fleetstore.NewFleetStore(f.db, f.log.WithField("pkg", "fleet-store")),
			catalogstore.NewCatalogStore(f.db, f.log.WithField("pkg", "catalog-store")),
			eventsSvc, f.log)
		f.checkpointSvc = checkpointservice.NewServiceHandler(cpStore)
		f.baseConfig = packagemode.PackageModeTemplateMigrationConfig{PageSize: 50, BatchSize: 50, TimeBudget: time.Minute}
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(f.ctx, f.log, f.cfg, f.db, f.dbName)).To(Succeed())
	})

	return f
}

func (f *osGuardFixture) task(taskConfig packagemode.PackageModeTemplateMigrationConfig) *packagemode.PackageModeFleetTemplateMigrationTask {
	task, err := packagemode.NewPackageModeFleetTemplateMigrationTask(f.fleetSvc, f.checkpointSvc, taskConfig, f.log)
	Expect(err).NotTo(HaveOccurred())
	return task
}

func (f *osGuardFixture) forwardTask() *packagemode.PackageModeFleetTemplateMigrationTask {
	return f.task(f.baseConfig)
}

func (f *osGuardFixture) reverseTask(target packagemode.OsGuardTarget, operationID string, dryRun bool) *packagemode.PackageModeFleetTemplateMigrationTask {
	taskConfig := f.baseConfig
	taskConfig.Reverse = true
	taskConfig.ReverseTarget = target
	taskConfig.OperationID = operationID
	taskConfig.DryRun = dryRun
	return f.task(taskConfig)
}

func (f *osGuardFixture) createFleet(name, image string, owner *string) {
	fleet := domain.Fleet{
		ApiVersion: domain.FleetAPIVersion,
		Kind:       domain.FleetKind,
		Metadata:   domain.ObjectMeta{Name: lo.ToPtr(name), Owner: owner},
	}
	if image != "" {
		fleet.Spec.Template.Spec.Os = &domain.DeviceOsSpec{Image: image}
	}
	created, status := f.fleetSvc.CreateFleet(f.ctx, f.orgID, fleet)
	Expect(status.Code).To(BeEquivalentTo(201), "creating %q: %s", name, status.Message)
	Expect(created).NotTo(BeNil())
}

func (f *osGuardFixture) readFleet(name string) *domain.Fleet {
	fleet, status := f.fleetSvc.GetFleet(f.ctx, f.orgID, name, domain.GetFleetParams{})
	Expect(status.Code).To(BeEquivalentTo(200))
	return fleet
}

func (f *osGuardFixture) image(name string) string {
	return f.readFleet(name).Spec.Template.Spec.Os.Image
}

func (f *osGuardFixture) resourceVersion(name string) string {
	return lo.FromPtr(f.readFleet(name).Metadata.ResourceVersion)
}

var _ = Describe("PackageModeFleetTemplateRollback", func() {
	f := newOsGuardFixture()

	It("should produce an inline predicate the real admission path accepts", func() {
		f.createFleet("guarded", osGuardHelperForm, nil)

		f.reverseTask(packagemode.OsGuardTargetPredicate, "op-1", false).Poll(f.ctx, f.orgID)

		rolled := f.readFleet("guarded")
		Expect(rolled.Spec.Template.Spec.Os.Image).To(Equal(osGuardPredicateForm))
		Expect(rolled.Validate()).To(BeEmpty())
		_, status := f.fleetSvc.ReplaceFleet(f.ctx, f.orgID, "guarded", *rolled, false)
		Expect(status.Code).To(BeEquivalentTo(200), status.Message)
	})

	It("should restore the unguarded image and leave unrecognized shapes alone", func() {
		ownedBySync := lo.ToPtr("ResourceSync/from-git")
		f.createFleet("guarded", osGuardHelperForm, nil)
		f.createFleet("compound", `{{ if and deviceHasImageMode (eq .metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`, nil)
		f.createFleet("unrelated", "{{ if .metadata.labels.tier }}quay.io/org/os:v9{{ end }}", nil)
		f.createFleet("plain", "quay.io/org/os:v2", nil)
		f.createFleet("from-git", osGuardHelperForm, ownedBySync)

		untouched := map[string]string{}
		for _, name := range []string{"compound", "unrelated", "plain", "from-git"} {
			untouched[name] = f.resourceVersion(name)
		}

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)

		Expect(f.image("guarded")).To(Equal("quay.io/org/os:v2"))
		for name, before := range untouched {
			Expect(f.resourceVersion(name)).To(Equal(before), "%s must be untouched", name)
		}
	})

	It("should make no writes when the same operation runs again", func() {
		f.createFleet("guarded", osGuardHelperForm, nil)

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
		afterFirst := f.resourceVersion("guarded")

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)

		Expect(f.resourceVersion("guarded")).To(Equal(afterFirst), "a completed rollback must not write again")
	})

	It("should scan again under a new operation without replaying the earlier completion", func() {
		f.createFleet("first", osGuardHelperForm, nil)
		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
		Expect(f.image("first")).To(Equal("quay.io/org/os:v2"))

		// A fleet guarded after the first rollback completed is only reached by
		// a rollback that is a different operation.
		f.createFleet("second", osGuardHelperForm, nil)
		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
		Expect(f.image("second")).To(Equal(osGuardHelperForm))

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-2", false).Poll(f.ctx, f.orgID)
		Expect(f.image("second")).To(Equal("quay.io/org/os:v2"))
	})

	It("should keep a preview out of the live rollback's progress", func() {
		f.createFleet("guarded", osGuardHelperForm, nil)
		before := f.resourceVersion("guarded")

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", true).Poll(f.ctx, f.orgID)
		Expect(f.resourceVersion("guarded")).To(Equal(before), "a preview must not write")

		// The completed preview must not stand in for the live rollback.
		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
		Expect(f.image("guarded")).To(Equal("quay.io/org/os:v2"))
	})

	It("should let the forward migration guard again after a clean literal rollback", func() {
		f.createFleet("literal", "quay.io/org/os:v2", nil)

		f.forwardTask().Poll(f.ctx, f.orgID)
		Expect(f.image("literal")).To(Equal(osGuardHelperForm))

		f.reverseTask(packagemode.OsGuardTargetLiteral, "op-1", false).Poll(f.ctx, f.orgID)
		Expect(f.image("literal")).To(Equal("quay.io/org/os:v2"))

		// The rollback cleared the forward state, so a deliberate roll forward
		// reapplies the guard instead of reading a stale completion.
		f.forwardTask().Poll(f.ctx, f.orgID)
		Expect(f.image("literal")).To(Equal(osGuardHelperForm))
	})

	It("should keep the forward state when an undo completes", func() {
		f.createFleet("literal", "quay.io/org/os:v2", nil)
		f.forwardTask().Poll(f.ctx, f.orgID)

		f.reverseTask(packagemode.OsGuardTargetPredicate, "op-1", false).Poll(f.ctx, f.orgID)
		Expect(f.image("literal")).To(Equal(osGuardPredicateForm))

		afterUndo := f.resourceVersion("literal")
		f.forwardTask().Poll(f.ctx, f.orgID)
		Expect(f.resourceVersion("literal")).To(Equal(afterUndo),
			"an undo must not clear the forward state and cause a re-guard")
	})
})
