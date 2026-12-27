package migration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/migration"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/store"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	"github.com/flightctl/flightctl/internal/tasks"
	agenttransport "github.com/flightctl/flightctl/internal/transport/agent/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/worker_client"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

var _ = Describe("Agents after an upgrade from release-1.5", func() {
	var (
		log     *logrus.Logger
		ctx     context.Context
		db      *gorm.DB
		devices deviceservice.Service
		fleets  fleetservice.Service
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		cfg, dbName, created, err := testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, created, dbName)).To(Succeed()) })
		db = created.WithContext(ctx)
		loadRelease15(db)
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
	})

	organization := func(name string) uuid.UUID {
		GinkgoHelper()
		var id uuid.UUID
		Expect(db.Raw("SELECT id FROM organizations WHERE external_id = ?", name).Row().Scan(&id)).To(Succeed())
		return id
	}
	eventService := func() events.Service {
		producer := queues.NewMockQueueProducer(gomock.NewController(GinkgoT()))
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		return events.NewServiceHandler(eventstore.NewEventStore(db, log), worker_client.NewWorkerClient(producer, log), log)
	}
	JustBeforeEach(func() {
		fleetStore := fleetstore.NewFleetStore(db, log)
		devices = deviceservice.NewDeviceServiceHandler(devicestore.NewDeviceStore(db, log), nil, fleetStore, eventService(), nil, "", log)
		fleets = fleetservice.NewServiceHandler(fleetStore, nil, eventService(), log)
	})
	fields := func(response []byte, without []string) map[string]any {
		GinkgoHelper()
		var device map[string]any
		Expect(json.Unmarshal(response, &device)).To(Succeed())
		for _, field := range without {
			delete(device, field)
			delete(device["metadata"].(map[string]any), field)
		}
		return device
	}
	expectSameResponses := func(without ...string) {
		GinkgoHelper()
		file, err := os.ReadFile("testdata/release-1.5.rendered.json")
		Expect(err).NotTo(HaveOccurred())
		var responses map[string]json.RawMessage
		Expect(json.Unmarshal(file, &responses)).To(Succeed())
		Expect(responses).To(HaveLen(4))
		handler := agenttransport.NewAgentTransportHandler(devices, nil, nil, convertv1beta1.NewConverter(), nil, log)
		for key, before := range responses {
			organizationName, device, _ := strings.Cut(key, "/")
			org := organization(organizationName)
			requestCtx := context.WithValue(util.WithOrganizationID(ctx, org), consts.IdentityCtxKey, middleware.NewAgentIdentity(device, org.String(), device, time.Time{}))
			response := httptest.NewRecorder()
			handler.GetRenderedDevice(response, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(requestCtx), device, api.GetRenderedDeviceParams{})
			Expect(response.Code).To(Equal(http.StatusOK), key)
			Expect(fields(response.Body.Bytes(), without)).To(Equal(fields(before, without)), key)
		}
	}

	It("When an agent asks for its rendered device it should get the response of release-1.5", func() {
		expectSameResponses()
	})

	It("When messages of release-1.5 are processed it should not render a device again", func() {
		rows := func(from string) []string {
			GinkgoHelper()
			var rows []string
			// The rollout writes the same template version again and computes the status, which changes these columns.
			Expect(db.Raw("SELECT (to_jsonb(r) - '{resource_version,updated_at,status,service_conditions}'::text[])::text FROM " + from + " ORDER BY org_id, name").Scan(&rows).Error).To(Succeed())
			return rows
		}
		// A changed status is the only reason for a new event, and it does not lead to rendering.
		const events = "events r WHERE reason <> 'DeviceLabelReconciliationRequested'"
		devicesBefore, eventsBefore := rows("devices r"), rows(events)

		templateVersions := templateversionservice.NewServiceHandler(templateversionstore.NewTemplateVersionStore(db, log), nil, eventService(), log)
		dependencies := dependencyrefservice.NewServiceHandler(dependencyrefstore.NewDependencyRefStore(db, log), log)
		for _, name := range []string{"first", "second"} {
			org := organization(name)
			fleet := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "edge"}}
			device := domain.Event{InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "member"}}
			Expect(tasks.NewFleetSelectorMatchingLogic(log, devices, fleets, org, fleet).FleetSelectorUpdated(ctx)).To(Succeed())
			Expect(tasks.NewFleetRolloutsLogic(log, fleets, templateVersions, devices, dependencies, org, fleet).RolloutFleet(ctx)).To(Succeed())
			Expect(tasks.NewFleetRolloutsLogic(log, fleets, templateVersions, devices, dependencies, org, device).RolloutDevice(ctx)).To(Succeed())
		}

		Expect(rows("devices r")).To(Equal(devicesBefore))
		Expect(rows(events)).To(Equal(eventsBefore))
		expectSameResponses("resourceVersion", "status")
	})
})
