package packagemode

import (
	"context"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// guardWrite records one forward guard write captured by guardWriteSpy.
type guardWrite struct {
	orgID uuid.UUID
	name  string
	image string
}

// guardWriteSpy embeds MockService and captures forward guard writes from
// both the old path (ReplaceFleetRequireExisting) and the locked path
// (MutateFleetOsImage) so the same assertions work at both baselines.
type guardWriteSpy struct {
	*fleetservice.MockService
	writes []guardWrite
	fleet  *domain.Fleet
}

// ReplaceFleetRequireExisting captures a forward guard write from the old path.
func (s *guardWriteSpy) ReplaceFleetRequireExisting(_ context.Context, orgID uuid.UUID, name string, fleet domain.Fleet) (*domain.Fleet, domain.Status) {
	img := ""
	if fleet.Spec.Template.Spec.Os != nil {
		img = fleet.Spec.Template.Spec.Os.Image
	}
	s.writes = append(s.writes, guardWrite{orgID: orgID, name: name, image: img})
	return &fleet, domain.StatusOK()
}

// MutateFleetOsImage captures a forward guard write from the locked path.
func (s *guardWriteSpy) MutateFleetOsImage(_ context.Context, orgID uuid.UUID, name string, mutate func(*domain.Fleet) (string, bool)) (*domain.Fleet, domain.Status) {
	if s.fleet == nil {
		return nil, domain.StatusResourceNotFound("Fleet", "")
	}
	newImage, write := mutate(s.fleet)
	if !write {
		return nil, domain.StatusOK()
	}
	s.writes = append(s.writes, guardWrite{orgID: orgID, name: name, image: newImage})
	result := *s.fleet
	if result.Spec.Template.Spec.Os != nil {
		os := *result.Spec.Template.Spec.Os
		os.Image = newImage
		result.Spec.Template.Spec.Os = &os
	}
	return &result, domain.StatusOK()
}

func deviceList(devices ...domain.Device) *domain.DeviceList {
	return &domain.DeviceList{Items: devices}
}

func packageModeDevice(name string) domain.Device {
	return domain.Device{
		Metadata: domain.ObjectMeta{
			Name:   lo.ToPtr(name),
			Labels: &map[string]string{osModeLabelKey: string(domain.OsModePackage)},
		},
	}
}

func TestMigrationGuardsOnlyFleetsWithAPackageModeMember(t *testing.T) {
	tests := []struct {
		name      string
		members   *domain.DeviceList
		wantWrite bool
	}{
		{
			name:      "When the fleet has a package-mode member it should guard the template",
			members:   deviceList(packageModeDevice("d1")),
			wantWrite: true,
		},
		{
			name:      "When the fleet has no package-mode member it should leave the template alone",
			members:   deviceList(),
			wantWrite: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mock := fleetservice.NewMockService(ctrl)
			deviceSvc := deviceservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			srcFleet := fleetWithImage("f1", "quay.io/org/os:v2")
			spy := &guardWriteSpy{MockService: mock, fleet: &srcFleet}

			mock.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, srcFleet), domain.StatusOK())
			deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
				Return(tt.members, domain.StatusOK())

			task, err := NewPackageModeFleetTemplateMigrationTask(spy, checkpoints, migrationTestConfig(), testLogger(),
				WithPackageModeMemberProbe(deviceSvc))
			require.NoError(t, err)
			task.Poll(context.Background(), orgID)

			stored := checkpoints.stored(t, orgID)
			require.Equal(t, packageModeMigrationComplete, stored.Phase)
			if tt.wantWrite {
				require.Equal(t, 1, stored.Transformed)
				require.Len(t, spy.writes, 1, "exactly one guard write expected")
				require.Equal(t, orgID, spy.writes[0].orgID)
				require.Equal(t, "f1", spy.writes[0].name)
				require.Contains(t, spy.writes[0].image, "quay.io/org/os:v2")
			} else {
				require.Zero(t, stored.Transformed)
				require.Empty(t, spy.writes, "no write must occur when no package-mode member exists")
			}
		})
	}
}

func TestMigrationProbesTheExactFleetAndOrganization(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	deviceSvc := deviceservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleetWithImage("edge-fleet", "quay.io/org/os:v2")), domain.StatusOK())

	var params domain.ListDevicesParams
	deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, p domain.ListDevicesParams, _ any) (*domain.DeviceList, domain.Status) {
			params = p
			return deviceList(packageModeDevice("d1")), domain.StatusOK()
		})
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithPackageModeMemberProbe(deviceSvc))
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, "metadata.owner="+util.ResourceOwner(domain.FleetKind, "edge-fleet"), lo.FromPtr(params.FieldSelector))
	require.Equal(t, osModeLabelKey+"="+string(domain.OsModePackage), lo.FromPtr(params.LabelSelector))
	require.EqualValues(t, 1, lo.FromPtr(params.Limit), "the probe must ask for at most one member")
}

func TestMigrationTreatsAFailedProbeAsARetryNotAnAbsentMember(t *testing.T) {
	tests := []struct {
		name    string
		devices *domain.DeviceList
		status  domain.Status
	}{
		{
			name:   "When the probe returns an error status it should retry",
			status: domain.Status{Code: http.StatusInternalServerError, Message: "boom"},
		},
		{
			name:   "When the probe returns no result it should retry",
			status: domain.StatusOK(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			deviceSvc := deviceservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, fleetWithImage("f1", "quay.io/org/os:v2")), domain.StatusOK())
			deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
				Return(tt.devices, tt.status)
			// No write expectation: a failed probe must never be read as a
			// successful rewrite.

			task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
				WithPackageModeMemberProbe(deviceSvc))
			require.NoError(t, err)
			task.Poll(context.Background(), orgID)

			stored := checkpoints.stored(t, orgID)
			require.Equal(t, []string{"f1"}, stored.Retry, "a failed probe must leave the fleet owing a retry")
			require.NotEqual(t, packageModeMigrationComplete, stored.Phase,
				"a failed probe must not let the run complete")
			require.Zero(t, stored.Transformed)
		})
	}
}

func TestMigrationRecoversAfterAFailedProbe(t *testing.T) {
	ctrl := gomock.NewController(t)
	mock := fleetservice.NewMockService(ctrl)
	deviceSvc := deviceservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	srcFleet := fleetWithImage("f1", "quay.io/org/os:v2")
	spy := &guardWriteSpy{MockService: mock, fleet: &srcFleet}

	mock.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, srcFleet), domain.StatusOK()).AnyTimes()
	mock.EXPECT().GetFleet(gomock.Any(), orgID, "f1", gomock.Any()).
		Return(&srcFleet, domain.StatusOK()).AnyTimes()

	gomock.InOrder(
		deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
			Return(nil, domain.Status{Code: http.StatusServiceUnavailable, Message: "unavailable"}),
		deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
			Return(deviceList(packageModeDevice("d1")), domain.StatusOK()).AnyTimes(),
	)

	task, err := NewPackageModeFleetTemplateMigrationTask(spy, checkpoints, migrationTestConfig(), testLogger(),
		WithPackageModeMemberProbe(deviceSvc))
	require.NoError(t, err)

	task.Poll(context.Background(), orgID)
	require.Equal(t, []string{"f1"}, checkpoints.stored(t, orgID).Retry)
	require.Empty(t, spy.writes, "no write before the probe succeeds")

	task.Poll(context.Background(), orgID)
	stored := checkpoints.stored(t, orgID)
	require.Empty(t, stored.Retry, "the fleet must no longer owe a retry once the probe succeeds")
	require.GreaterOrEqual(t, stored.Transformed, 1)
	require.GreaterOrEqual(t, len(spy.writes), 1)
	require.Equal(t, orgID, spy.writes[0].orgID)
	require.Equal(t, "f1", spy.writes[0].name)
}

func TestMigrationProbesDuringADryRun(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	deviceSvc := deviceservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleetWithImage("f1", "quay.io/org/os:v2")), domain.StatusOK())
	// The preview must reflect what a live run would do, so it probes too.
	deviceSvc.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), gomock.Nil()).
		Return(deviceList(), domain.StatusOK())

	config := migrationTestConfig()
	config.DryRun = true
	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger(),
		WithPackageModeMemberProbe(deviceSvc))
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Zero(t, checkpoints.storedMode(t, orgID, packageModeMigrationModeDry).Transformed)
}

func TestMigrationDoesNotProbeFleetsItWouldNotWrite(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	deviceSvc := deviceservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleets := []domain.Fleet{
		fleetWithImage("already-guarded", guardedOsImage("quay.io/org/os:v2")),
		resourceSyncOwnedFleet("from-git", "quay.io/org/os:v2"),
		fleetWithImage("no-image", ""),
	}
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleets...), domain.StatusOK())
	// No ListDevices expectation: the cheap checks decide these fleets, so no
	// probe may be issued for them.

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithPackageModeMemberProbe(deviceSvc))
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.stored(t, orgID)
	require.Zero(t, stored.Transformed)
	require.Len(t, stored.Deferred, 1)
	require.Equal(t, "from-git", stored.Deferred[0].Name)
}

func TestReverseDoesNotProbeForPackageModeMembers(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	deviceSvc := deviceservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("f1", "quay.io/org/os:v2")), domain.StatusOK())
	// This test is about the probe, not about which write the rollback makes,
	// so both fleet-write paths are permitted and neither is required. That
	// keeps the test pinned to its subject while the rollback's write path
	// moves to the locked-row mutation.
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "f1", gomock.Any()).
		Return(&domain.Fleet{}, domain.StatusOK()).AnyTimes()
	fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, "f1", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string,
			mutate func(*domain.Fleet) (string, bool),
		) (*domain.Fleet, domain.Status) {
			locked := guardedFleet("f1", "quay.io/org/os:v2")
			newImage, write := mutate(&locked)
			if !write {
				return nil, domain.StatusOK()
			}
			result := guardedFleet("f1", newImage)
			return &result, domain.StatusOK()
		}).AnyTimes()
	// No ListDevices expectation: a rollback removes a guard whether or not a
	// package-mode device is present today.

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger(),
		WithPackageModeMemberProbe(deviceSvc))
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 1, checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false)).Transformed)
}

func TestMigrationGuardsEveryEligibleFleetWithoutAProbe(t *testing.T) {
	ctrl := gomock.NewController(t)
	mock := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	srcFleet := fleetWithImage("f1", "quay.io/org/os:v2")
	spy := &guardWriteSpy{MockService: mock, fleet: &srcFleet}

	mock.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, srcFleet), domain.StatusOK())

	task, err := NewPackageModeFleetTemplateMigrationTask(spy, checkpoints, migrationTestConfig(), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 1, checkpoints.stored(t, orgID).Transformed)
	require.Len(t, spy.writes, 1, "exactly one guard write expected without a probe")
	require.Equal(t, orgID, spy.writes[0].orgID)
	require.Equal(t, "f1", spy.writes[0].name)
	require.Contains(t, spy.writes[0].image, "quay.io/org/os:v2")
}
