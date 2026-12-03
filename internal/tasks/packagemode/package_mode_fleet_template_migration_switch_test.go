package packagemode

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestMigrationDoesNothingWhenDisabled(t *testing.T) {
	tests := []struct {
		name   string
		config func() PackageModeTemplateMigrationConfig
	}{
		{
			name: "When the forward migration is disabled it should do nothing",
			config: func() PackageModeTemplateMigrationConfig {
				c := migrationTestConfig()
				c.Disabled = true
				return c
			},
		},
		{
			name: "When a dry run is disabled it should do nothing",
			config: func() PackageModeTemplateMigrationConfig {
				c := migrationTestConfig()
				c.DryRun = true
				c.Disabled = true
				return c
			},
		},
		{
			name: "When a reverse run is disabled it should do nothing",
			config: func() PackageModeTemplateMigrationConfig {
				c := reverseTestConfig(OsGuardTargetLiteral)
				c.Disabled = true
				return c
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// No expectations at all: a disabled task must not discover,
			// transform, or record progress.
			fleetSvc := fleetservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, tt.config(), testLogger())
			require.NoError(t, err)
			task.Poll(context.Background(), orgID)

			require.Zero(t, checkpoints.writes, "a disabled task must not write a checkpoint")
			require.Empty(t, checkpoints.values, "a disabled task must not record progress")
		})
	}
}

func TestMigrationDoesNotTouchStoredProgressWhenDisabled(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	existing := packageModeMigrationCheckpoint{
		Version:     packageModeTemplateMigrationVersion,
		Phase:       packageModeMigrationRunning,
		Transformed: 4,
		Retry:       []string{"f1"},
	}
	checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, existing)

	config := migrationTestConfig()
	config.Disabled = true
	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.stored(t, orgID)
	require.Equal(t, packageModeMigrationRunning, stored.Phase, "progress must survive untouched so it resumes when re-enabled")
	require.Equal(t, 4, stored.Transformed)
	require.Equal(t, []string{"f1"}, stored.Retry)
	require.Zero(t, checkpoints.writes)
}

func TestMigrationRunsByDefault(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleetWithImage("f1", "quay.io/org/os:v2")), domain.StatusOK())
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 1, checkpoints.stored(t, orgID).Transformed,
		"the migration must still run automatically when nothing disables it")
}

func TestResetForwardOsGuardScanClearsOneOrganization(t *testing.T) {
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	ctx := context.Background()

	checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
		Version:     packageModeTemplateMigrationVersion,
		Phase:       packageModeMigrationComplete,
		Transformed: 9,
		Deferred:    []deferredFleet{{Name: "from-git", Owner: "ResourceSync/git"}},
	})

	require.NoError(t, ResetForwardOsGuardScan(ctx, checkpoints, orgID))

	stored := checkpoints.stored(t, orgID)
	require.Equal(t, packageModeMigrationPending, stored.Phase)
	require.Zero(t, stored.Transformed)
	require.Empty(t, stored.Deferred)
	require.Nil(t, stored.Cursor)
}

func TestResetForwardOsGuardScanIsIdempotent(t *testing.T) {
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	ctx := context.Background()

	require.NoError(t, ResetForwardOsGuardScan(ctx, checkpoints, orgID))
	first := checkpoints.rawLiveBytes(orgID)

	require.NoError(t, ResetForwardOsGuardScan(ctx, checkpoints, orgID))
	require.Equal(t, first, checkpoints.rawLiveBytes(orgID), "resetting twice must leave the same state")
}

func TestResetForwardOsGuardScanLeavesEverythingElseAlone(t *testing.T) {
	checkpoints := newFakeCheckpoints()
	target := uuid.New()
	other := uuid.New()
	ctx := context.Background()

	untouched := packageModeMigrationCheckpoint{
		Version:     packageModeTemplateMigrationVersion,
		Phase:       packageModeMigrationComplete,
		Transformed: 3,
	}
	otherModes := []string{
		packageModeMigrationModeDry,
		reverseModeName(OsGuardTargetPredicate, false),
		reverseModeName(OsGuardTargetPredicate, true),
		reverseModeName(OsGuardTargetLiteral, false),
		reverseModeName(OsGuardTargetLiteral, true),
	}
	for _, mode := range otherModes {
		checkpoints.seedMode(t, target, mode, untouched)
	}
	checkpoints.seedMode(t, other, packageModeMigrationModeLive, untouched)
	checkpoints.seedMode(t, target, packageModeMigrationModeLive, untouched)

	require.NoError(t, ResetForwardOsGuardScan(ctx, checkpoints, target))

	require.Equal(t, packageModeMigrationPending, checkpoints.storedMode(t, target, packageModeMigrationModeLive).Phase)
	for _, mode := range otherModes {
		require.Equal(t, packageModeMigrationComplete, checkpoints.storedMode(t, target, mode).Phase,
			"mode %s must be unaffected by a forward reset", mode)
		require.Equal(t, 3, checkpoints.storedMode(t, target, mode).Transformed)
	}
	require.Equal(t, packageModeMigrationComplete, checkpoints.storedMode(t, other, packageModeMigrationModeLive).Phase,
		"another organization must be unaffected")
}

func TestResetForwardOsGuardScanReportsAFailedWrite(t *testing.T) {
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	checkpoints.failKey(packageModeMigrationCheckpointKey(orgID, packageModeMigrationModeLive))

	require.Error(t, ResetForwardOsGuardScan(context.Background(), checkpoints, orgID))
}

func TestMigrationResumesAfterAReset(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
		Version: packageModeTemplateMigrationVersion,
		Phase:   packageModeMigrationComplete,
	})

	require.NoError(t, ResetForwardOsGuardScan(context.Background(), checkpoints, orgID))

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleetWithImage("f1", "quay.io/org/os:v2")), domain.StatusOK())
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 1, checkpoints.stored(t, orgID).Transformed, "a reset organization must be scanned again")
}
