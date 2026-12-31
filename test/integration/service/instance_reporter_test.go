package service_test

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/reporter"
	"github.com/flightctl/flightctl/internal/instance/reporter/reportertest"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
	"k8s.io/utils/clock"
)

var _ = Describe("Instance reporter", func() {
	It("TestReporterRegistersApprovesAndReports", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		server := reportertest.NewServer(t)
		instanceStore := newInstanceStore(t, ctx)

		bootstrapCert, bootstrapKey := server.NewClientCertificate(t, "bootstrap:test")
		reporterUnderTest := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), bootstrapCert, bootstrapKey, config.MinReportInterval)
		stop := startReporter(t, reporterUnderTest)
		defer stop()

		identity := waitForIdentity(t, ctx, instanceStore)
		require.Eventually(t, func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)

		server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")
		var connectedState *model.InstanceExportState
		var heartbeat *instancev1.DeviceReport
		require.Eventually(t, func() bool {
			reports := server.Reports()
			if len(reports) == 0 {
				return false
			}
			state, err := instanceStore.GetExportState(ctx)
			if err != nil || state == nil || state.State != domain.ParentConnectionStateConnected || state.LastReportTime == nil {
				return false
			}
			connectedState = state
			heartbeat = reports[0].Report
			return true
		}, 10*time.Second, 20*time.Millisecond)
		require.NotNil(t, connectedState)
		require.Empty(t, connectedState.LastErrorReason)
		// The revised contract reports devices only. A heartbeat is an empty
		// DeviceReport with no organization, projections, or tombstones.
		require.NotNil(t, heartbeat)
		require.NotEmpty(t, heartbeat.GetReportId())
		require.Empty(t, heartbeat.GetOrganization())
		require.Empty(t, heartbeat.GetDevices())
		require.Empty(t, heartbeat.GetTombstones())
		stop()

		// After approval the bootstrap material is no longer needed.
		restarted := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), nil, nil, config.MinReportInterval)
		reportsBefore := len(server.Reports())
		stopRestarted := startReporter(t, restarted)
		defer stopRestarted()
		require.Eventually(t, func() bool {
			return len(server.Reports()) > reportsBefore
		}, 10*time.Second, 20*time.Millisecond)
		stopRestarted()

		restartedIdentity, err := instanceStore.GetIdentity(ctx)
		require.NoError(t, err)
		require.Equal(t, identity.InstanceID, restartedIdentity.InstanceID)
		require.Equal(t, identity.PrivateKey, restartedIdentity.PrivateKey)
		require.Equal(t, identity.CSR, restartedIdentity.CSR)
	})

	It("TestReporterFirstAndIncrementalDeviceSync", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))

		orgID := uuid.New()
		parentOrgID := uuid.New()
		server := reportertest.NewServer(t, reportertest.WithGrants(&instancev1.Grant{
			ChildOrgId:  orgID.String(),
			ParentOrgId: parentOrgID.String(),
			GrantId:     "grant-1",
		}))
		instanceStore, db := newInstanceStoreWithDB(t, ctx)

		bootstrapCert, bootstrapKey := server.NewClientCertificate(t, "bootstrap:test")
		orgName := orgID.String()
		organization := &domain.Organization{Metadata: domain.ObjectMeta{Name: &orgName}}
		reporterUnderTest := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), bootstrapCert, bootstrapKey, 200*time.Millisecond, organization)
		identity, err := reporterUnderTest.EnsureIdentity(ctx)
		require.NoError(t, err)

		now := time.Now().UTC()
		device := &model.FederatedDevice{
			OrgID:          orgID,
			Fingerprint:    "fingerprint-1",
			Name:           "device-1",
			SourceInstance: identity.InstanceID.String(),
			SourceOrg:      orgID.String(),
			IsLocal:        true,
			Labels:         model.MakeJSONMap(map[string]string{"revision": "1"}),
			Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
			LastReceivedAt: now,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, db.Create(device).Error)

		stop := startReporter(t, reporterUnderTest)
		defer stop()

		require.Eventually(t, func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)
		server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")

		var first *instancev1.DeviceReport
		require.Eventually(t, func() bool {
			for _, record := range server.Reports() {
				if record.Report.GetOrganization() == orgID.String() && len(record.Report.GetDevices()) > 0 {
					first = record.Report
					return true
				}
			}
			return false
		}, 10*time.Second, 20*time.Millisecond)
		require.NotNil(t, first)
		require.Equal(t, "fingerprint-1", first.GetDevices()[0].GetFingerprint())
		require.Equal(t, identity.InstanceID.String(), first.GetDevices()[0].GetSourceInstance())
		require.Equal(t, map[string]string{"revision": "1"}, first.GetDevices()[0].GetLabels())
		require.Equal(t, int64(1), first.GetDevices()[0].GetToken())

		require.Eventually(t, func() bool {
			var state model.DeviceReportState
			if err := db.Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").Take(&state).Error; err != nil {
				return false
			}
			return state.AckedToken != nil && *state.AckedToken == state.CurrentToken
		}, 10*time.Second, 20*time.Millisecond)

		device.Labels = model.MakeJSONMap(map[string]string{"revision": "2"})
		device.Status = model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Degraded"}}`))
		require.NoError(t, db.Save(device).Error)
		var storedDevice model.FederatedDevice
		require.NoError(t, db.Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").Take(&storedDevice).Error)
		require.Equal(t, "2", storedDevice.Labels["revision"])
		var storedState model.DeviceReportState
		require.NoError(t, db.Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").Take(&storedState).Error)
		require.Equal(t, int64(2), storedState.CurrentToken)

		require.Eventually(t, func() bool {
			for _, record := range server.Reports() {
				for _, projected := range record.Report.GetDevices() {
					if projected.GetFingerprint() == "fingerprint-1" && projected.GetLabels()["revision"] == "2" {
						return projected.GetToken() == 2
					}
				}
			}
			return false
		}, 10*time.Second, 20*time.Millisecond)

		require.NoError(t, db.Delete(device).Error)
		require.Eventually(t, func() bool {
			for _, record := range server.Reports() {
				for _, tombstone := range record.Report.GetTombstones() {
					if tombstone.GetFingerprint() == "fingerprint-1" {
						return tombstone.GetToken() == 3
					}
				}
			}
			return false
		}, 10*time.Second, 20*time.Millisecond)
	})

	It("TestReporterReconnectsAndReappliesLostAcknowledgement", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))

		orgID := uuid.New()
		server := reportertest.NewServer(t,
			reportertest.WithGrants(&instancev1.Grant{
				ChildOrgId:  orgID.String(),
				ParentOrgId: uuid.NewString(),
				GrantId:     "grant-1",
			}),
			reportertest.WithDroppedReportAcks(1),
		)
		instanceStore, db := newInstanceStoreWithDB(t, ctx)

		bootstrapCert, bootstrapKey := server.NewClientCertificate(t, "bootstrap:test")
		orgName := orgID.String()
		organization := &domain.Organization{Metadata: domain.ObjectMeta{Name: &orgName}}
		reporterUnderTest := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), bootstrapCert, bootstrapKey, 200*time.Millisecond, organization)
		identity, err := reporterUnderTest.EnsureIdentity(ctx)
		require.NoError(t, err)

		now := time.Now().UTC()
		require.NoError(t, db.Create(&model.FederatedDevice{
			OrgID:          orgID,
			Fingerprint:    "fingerprint-1",
			Name:           "device-1",
			SourceInstance: identity.InstanceID.String(),
			SourceOrg:      orgID.String(),
			IsLocal:        true,
			Labels:         model.MakeJSONMap(map[string]string{"revision": "1"}),
			Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
			LastReceivedAt: now,
			CreatedAt:      now,
			UpdatedAt:      now,
		}).Error)

		stop := startReporter(t, reporterUnderTest)
		defer stop()

		require.Eventually(t, func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)
		server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")

		var reports []*instancev1.DeviceReport
		require.Eventually(t, func() bool {
			reports = nil
			for _, record := range server.Reports() {
				if record.Report.GetOrganization() == orgID.String() && len(record.Report.GetDevices()) > 0 {
					reports = append(reports, record.Report)
				}
			}
			return len(reports) >= 2
		}, 15*time.Second, 20*time.Millisecond)
		require.Equal(t, "fingerprint-1", reports[0].GetDevices()[0].GetFingerprint())
		require.Equal(t, "fingerprint-1", reports[1].GetDevices()[0].GetFingerprint())
		require.Equal(t, int64(1), reports[0].GetDevices()[0].GetToken())
		require.Equal(t, int64(1), reports[1].GetDevices()[0].GetToken())
		require.NotEqual(t, reports[0].GetReportId(), reports[1].GetReportId())

		require.Eventually(t, func() bool {
			var state model.DeviceReportState
			if err := db.Where("org_id = ? AND fingerprint = ?", orgID, "fingerprint-1").Take(&state).Error; err != nil {
				return false
			}
			return state.AckedToken != nil && *state.AckedToken == state.CurrentToken
		}, 10*time.Second, 20*time.Millisecond)
	})

	It("TestReporterBootstrapReplacementKeepsIdentity", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		server := reportertest.NewServer(t)
		instanceStore := newInstanceStore(t, ctx)

		firstCert, firstKey := server.NewClientCertificate(t, "bootstrap:first")
		first := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), firstCert, firstKey, config.MinReportInterval)
		stopFirst := startReporter(t, first)
		identity := waitForIdentity(t, ctx, instanceStore)
		require.Eventually(t, func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)
		stopFirst()

		secondCert, secondKey := server.NewClientCertificate(t, "bootstrap:second")
		second := newIntegrationReporter(t, instanceStore, "https://"+server.Addr(), server.CABundle(), secondCert, secondKey, config.MinReportInterval)
		stopSecond := startReporter(t, second)
		defer stopSecond()
		require.Eventually(t, func() bool {
			return server.HasRegistration(identity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)

		server.SetRegistrationState(instancev1.RegistrationState_REGISTRATION_STATE_APPROVED, "")
		require.Eventually(t, func() bool {
			return len(server.Reports()) > 0
		}, 10*time.Second, 20*time.Millisecond)
		stopSecond()

		replacementIdentity, err := instanceStore.GetIdentity(ctx)
		require.NoError(t, err)
		require.Equal(t, identity.InstanceID, replacementIdentity.InstanceID)
		require.Equal(t, identity.PrivateKey, replacementIdentity.PrivateKey)
		require.Equal(t, identity.CSR, replacementIdentity.CSR)
	})

	It("TestReporterEmptyDatabaseRegistersNewIdentity", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		server := reportertest.NewServer(t)

		firstStore := newInstanceStore(t, ctx)
		bootstrapCert, bootstrapKey := server.NewClientCertificate(t, "bootstrap:first")
		first := newIntegrationReporter(t, firstStore, "https://"+server.Addr(), server.CABundle(), bootstrapCert, bootstrapKey, config.MinReportInterval)
		stopFirst := startReporter(t, first)
		firstIdentity := waitForIdentity(t, ctx, firstStore)
		require.Eventually(t, func() bool {
			return server.HasRegistration(firstIdentity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)
		stopFirst()

		secondStore := newInstanceStore(t, ctx)
		secondCert, secondKey := server.NewClientCertificate(t, "bootstrap:second")
		second := newIntegrationReporter(t, secondStore, "https://"+server.Addr(), server.CABundle(), secondCert, secondKey, config.MinReportInterval)
		stopSecond := startReporter(t, second)
		defer stopSecond()
		secondIdentity := waitForIdentity(t, ctx, secondStore)
		require.Eventually(t, func() bool {
			return server.HasRegistration(secondIdentity.InstanceID.String())
		}, 10*time.Second, 20*time.Millisecond)
		stopSecond()

		require.NotEqual(t, firstIdentity.InstanceID, secondIdentity.InstanceID)
		require.True(t, server.HasRegistration(firstIdentity.InstanceID.String()), "the parent keeps the old instance registration")
	})

	It("TestReporterUnreachableParentRecordsErrorAndKeepsRetrying", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		server := reportertest.NewServer(t)
		instanceStore := newInstanceStore(t, ctx)

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		unreachableURL := "https://" + listener.Addr().String()
		require.NoError(t, listener.Close())

		bootstrapCert, bootstrapKey := server.NewClientCertificate(t, "bootstrap:test")
		reporterUnderTest := newIntegrationReporter(t, instanceStore, unreachableURL, server.CABundle(), bootstrapCert, bootstrapKey, config.MinReportInterval)
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- reporterUnderTest.Run(runCtx)
		}()

		require.Eventually(t, func() bool {
			state, err := instanceStore.GetExportState(ctx)
			return err == nil && state != nil && state.LastErrorReason != ""
		}, 10*time.Second, 20*time.Millisecond)

		select {
		case err := <-done:
			t.Fatalf("reporter stopped instead of retrying: %v", err)
		default:
		}

		cancel()
		require.NoError(t, <-done)
	})

})

func newInstanceStore(t reportertest.TestHelper, ctx context.Context) instancestore.Store {
	t.Helper()
	instanceStore, _ := newInstanceStoreWithDB(t, ctx)
	return instanceStore
}

func newInstanceStoreWithDB(t reportertest.TestHelper, ctx context.Context) (instancestore.Store, *gorm.DB) {
	t.Helper()
	log := flightlog.InitLogs()
	cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "instance_reporter_", store.InitDB)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, testdb.DeleteTestDB(ctx, log, cfg, db, dbName))
	})
	instanceStore := instancestore.NewStore(db, log.WithField("pkg", "instance-store"))
	require.NoError(t, instanceStore.InitialMigration(ctx))

	// Install the federated inventory schema and its triggers with the
	// migration owner so report state is advanced for the test.
	migrationDB, err := store.InitMigrationDB(cfg, log, store.WithoutMetricsServer())
	require.NoError(t, err)
	require.NoError(t, store.NewFederatedDeviceStore(migrationDB, log.WithField("pkg", "federated-device-migration")).InitialMigration(ctx))
	testdb.CloseDB(migrationDB)
	return instanceStore, db
}

func newIntegrationReporter(t reportertest.TestHelper, instanceStore instancestore.Store, parentURL string, caBundle, bootstrapCert, bootstrapKey []byte, reportInterval time.Duration, organizations ...*domain.Organization) *reporter.Reporter {
	t.Helper()
	validatedInterval := reportInterval
	if validatedInterval < config.MinReportInterval {
		validatedInterval = config.MinReportInterval
	}
	raw := config.InstanceReportingConfig{
		Enabled:        true,
		ParentURL:      parentURL,
		CABundle:       string(caBundle),
		ReportInterval: utilDuration(validatedInterval),
		DisplayName:    "child",
	}
	if len(bootstrapCert) > 0 {
		raw.BootstrapCertificate = string(bootstrapCert)
		raw.BootstrapKey = api.SecureString(bootstrapKey)
	}
	cfg, err := reporter.LoadConfig(raw)
	require.NoError(t, err)
	// Tests may use a short cadence to exercise reporting without waiting
	// for the production minimum. Clear Source so the run loop does not
	// reload the validated production cadence.
	cfg.ReportInterval = reportInterval
	cfg.Source = nil
	cfg.ApprovalPoll = poll.Config{
		BaseDelay:    10 * time.Millisecond,
		Factor:       1,
		MaxDelay:     10 * time.Millisecond,
		JitterFactor: 0,
		Rand:         rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
	}
	cfg.ReportPoll = poll.Config{
		BaseDelay:    10 * time.Millisecond,
		Factor:       1,
		MaxDelay:     10 * time.Millisecond,
		JitterFactor: 0,
		Rand:         rand.New(rand.NewPCG(3, 4)), //nolint:gosec // G404: deterministic test randomness
	}

	orgSvc := organizationservice.NewMockService(gomock.NewController(t))
	orgList := &domain.OrganizationList{}
	for _, organization := range organizations {
		if organization != nil {
			orgList.Items = append(orgList.Items, *organization)
		}
	}
	orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(orgList, domain.StatusOK()).AnyTimes()

	reporterUnderTest, err := reporter.New(cfg, reporter.Dependencies{
		Store:         instanceStore,
		Organizations: orgSvc,
		Clients:       reporter.NewClientFactory(),
		Clock:         clock.RealClock{},
		Rand:          rand.New(rand.NewPCG(5, 6)), //nolint:gosec // G404: deterministic test randomness
		Log:           logrus.New(),
	})
	require.NoError(t, err)
	return reporterUnderTest
}

func startReporter(t reportertest.TestHelper, reporterUnderTest *reporter.Reporter) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- reporterUnderTest.Run(ctx)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			require.NoError(t, <-done)
		})
	}
	t.Cleanup(stop)
	return stop
}

func waitForIdentity(t reportertest.TestHelper, ctx context.Context, instanceStore instancestore.Store) *model.InstanceIdentity {
	t.Helper()
	var identity *model.InstanceIdentity
	require.Eventually(t, func() bool {
		var err error
		identity, err = instanceStore.GetIdentity(ctx)
		return err == nil && identity != nil
	}, 10*time.Second, 20*time.Millisecond)
	return identity
}

func utilDuration(duration time.Duration) util.Duration {
	return util.Duration(duration)
}

var _ = Describe("Instance reporter disabled", func() {
	It("writes the not-configured state", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		instanceStore := newInstanceStore(t, ctx)

		cfg, err := reporter.LoadConfig(config.InstanceReportingConfig{Enabled: false})
		require.NoError(t, err)
		orgSvc := organizationservice.NewMockService(gomock.NewController(t))
		reporterUnderTest, err := reporter.New(cfg, reporter.Dependencies{
			Store:         instanceStore,
			Organizations: orgSvc,
			Clients:       reporter.NewClientFactory(),
			Clock:         clock.RealClock{},
			Rand:          rand.New(rand.NewPCG(7, 8)), //nolint:gosec // G404: deterministic test randomness
			Log:           logrus.New(),
		})
		require.NoError(t, err)
		require.NoError(t, reporterUnderTest.Run(ctx))

		state, err := instanceStore.GetExportState(ctx)
		require.NoError(t, err)
		require.NotNil(t, state)
		require.False(t, state.Configured)
		require.Equal(t, domain.ParentConnectionStateNotConfigured, state.State)
	})
})
