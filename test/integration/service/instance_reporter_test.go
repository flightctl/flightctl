package service_test

import (
	"context"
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
	. "github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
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
	log := flightlog.InitLogs()
	cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "instance_reporter_", store.InitDB)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, testdb.DeleteTestDB(ctx, log, cfg, db, dbName))
	})
	instanceStore := instancestore.NewStore(db, log.WithField("pkg", "instance-store"))
	require.NoError(t, instanceStore.InitialMigration(ctx))
	return instanceStore
}

func newIntegrationReporter(t reportertest.TestHelper, instanceStore instancestore.Store, parentURL string, caBundle, bootstrapCert, bootstrapKey []byte, reportInterval time.Duration) *reporter.Reporter {
	t.Helper()
	raw := config.InstanceReportingConfig{
		Enabled:        true,
		ParentURL:      parentURL,
		CABundle:       string(caBundle),
		ReportInterval: utilDuration(reportInterval),
		DisplayName:    "child",
	}
	if len(bootstrapCert) > 0 {
		raw.BootstrapCertificate = string(bootstrapCert)
		raw.BootstrapKey = api.SecureString(bootstrapKey)
	}
	cfg, err := reporter.LoadConfig(raw)
	require.NoError(t, err)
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
	orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{}, domain.StatusOK()).AnyTimes()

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
