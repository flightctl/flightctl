package packagemode

import (
	"context"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func reverseTestConfig(target OsGuardTarget) PackageModeTemplateMigrationConfig {
	config := migrationTestConfig()
	config.Reverse = true
	config.ReverseTarget = target
	config.OperationID = "op-1"
	return config
}

func guardedFleet(name, image string) domain.Fleet {
	return fleetWithImage(name, guardedOsImage(image))
}

func TestNewReverseMigrationTaskValidatesReverseSettings(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()

	tests := []struct {
		name    string
		mutate  func(*PackageModeTemplateMigrationConfig)
		wantErr bool
	}{
		{
			name:    "When reverse names no target it should be rejected",
			mutate:  func(c *PackageModeTemplateMigrationConfig) { c.ReverseTarget = "" },
			wantErr: true,
		},
		{
			name:    "When reverse names an unknown target it should be rejected",
			mutate:  func(c *PackageModeTemplateMigrationConfig) { c.ReverseTarget = "sideways" },
			wantErr: true,
		},
		{
			name:    "When reverse names no operation it should be rejected",
			mutate:  func(c *PackageModeTemplateMigrationConfig) { c.OperationID = "" },
			wantErr: true,
		},
		{
			name:   "When reverse is fully configured it should be accepted",
			mutate: func(c *PackageModeTemplateMigrationConfig) {},
		},
		{
			name: "When the forward migration names no operation it should still be accepted",
			mutate: func(c *PackageModeTemplateMigrationConfig) {
				c.Reverse = false
				c.ReverseTarget = ""
				c.OperationID = ""
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := reverseTestConfig(OsGuardTargetLiteral)
			tt.mutate(&config)
			_, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger())
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReverseMigrationRewritesTowardsTarget(t *testing.T) {
	tests := []struct {
		name      string
		target    OsGuardTarget
		image     string
		wantImage string
	}{
		{
			name:      "When undoing it should replace the helper with the inline predicate",
			target:    OsGuardTargetPredicate,
			image:     guardedOsImage("quay.io/org/os:v2"),
			wantImage: `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
		},
		{
			name:      "When rolling back to a literal it should remove the guard",
			target:    OsGuardTargetLiteral,
			image:     guardedOsImage("quay.io/org/os:v2"),
			wantImage: "quay.io/org/os:v2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, fleetWithImage("f1", tt.image)), domain.StatusOK())

			var written string
			fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "f1", gomock.Any()).
				DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, fleet domain.Fleet) (*domain.Fleet, domain.Status) {
					written = fleet.Spec.Template.Spec.Os.Image
					return &fleet, domain.StatusOK()
				})

			task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(tt.target), testLogger())
			require.NoError(t, err)
			task.Poll(context.Background(), orgID)

			require.Equal(t, tt.wantImage, written)
			stored := checkpoints.storedMode(t, orgID, reverseModeName(tt.target, false))
			require.Equal(t, packageModeMigrationComplete, stored.Phase)
			require.Equal(t, 1, stored.Transformed)
		})
	}
}

func TestReverseMigrationKeepsCheckpointsSeparate(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	// A completed forward run must not suppress a reverse run, and vice versa.
	checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
		Version: packageModeTemplateMigrationVersion,
		Phase:   packageModeMigrationComplete,
	})

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("f1", "quay.io/org/os:v2")), domain.StatusOK())
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetPredicate), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 1, checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetPredicate, false)).Transformed)
	require.Equal(t, packageModeMigrationComplete, checkpoints.storedMode(t, orgID, packageModeMigrationModeLive).Phase,
		"the forward checkpoint must be untouched by an undo run")
}

func TestReverseMigrationModeNamesAreDistinct(t *testing.T) {
	orgID := uuid.New()
	seen := map[string]string{}
	modes := []string{
		packageModeMigrationModeLive,
		packageModeMigrationModeDry,
		reverseModeName(OsGuardTargetPredicate, false),
		reverseModeName(OsGuardTargetPredicate, true),
		reverseModeName(OsGuardTargetLiteral, false),
		reverseModeName(OsGuardTargetLiteral, true),
	}
	for _, mode := range modes {
		key := packageModeMigrationCheckpointKey(orgID, mode)
		previous, clash := seen[key]
		require.False(t, clash, "mode %s and %s share checkpoint key %s", mode, previous, key)
		seen[key] = mode
	}

	other := uuid.New()
	require.NotEqual(t,
		packageModeMigrationCheckpointKey(orgID, reverseModeName(OsGuardTargetLiteral, false)),
		packageModeMigrationCheckpointKey(other, reverseModeName(OsGuardTargetLiteral, false)),
		"checkpoints must be separated by organization")
}

func TestReverseMigrationDryRunWritesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
		Version: packageModeTemplateMigrationVersion,
		Phase:   packageModeMigrationComplete,
	})

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("f1", "quay.io/org/os:v2")), domain.StatusOK())
	// No ReplaceFleetRequireExisting expectation: a dry run must not write.

	config := reverseTestConfig(OsGuardTargetLiteral)
	config.DryRun = true
	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 0, checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, true)).Transformed)
	require.Equal(t, packageModeMigrationComplete, checkpoints.storedMode(t, orgID, packageModeMigrationModeLive).Phase,
		"a dry run must never clear forward state")
}

func TestReverseMigrationStartsFreshForANewOperation(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	mode := reverseModeName(OsGuardTargetPredicate, false)

	// A rollback that completed under an earlier operation must not suppress a
	// later one.
	checkpoints.seedMode(t, orgID, mode, packageModeMigrationCheckpoint{
		Version:     packageModeTemplateMigrationVersion,
		Phase:       packageModeMigrationComplete,
		OperationID: "op-earlier",
		Transformed: 7,
	})

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("f1", "quay.io/org/os:v2")), domain.StatusOK())
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetPredicate), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, mode)
	require.Equal(t, "op-1", stored.OperationID)
	require.Equal(t, 1, stored.Transformed, "a new operation must not inherit the earlier operation's progress")
}

func TestReverseMigrationResumesTheSameOperation(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	mode := reverseModeName(OsGuardTargetPredicate, false)

	checkpoints.seedMode(t, orgID, mode, packageModeMigrationCheckpoint{
		Version:     packageModeTemplateMigrationVersion,
		Phase:       packageModeMigrationComplete,
		OperationID: "op-1",
		Transformed: 7,
	})

	// A completed run under the same operation costs one checkpoint read and
	// lists nothing.
	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetPredicate), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	require.Equal(t, 0, checkpoints.writes, "a completed operation must not be restarted or rewritten")
}

func TestReverseLiteralRollbackResetsForwardStateOnlyWhenClean(t *testing.T) {
	tests := []struct {
		name              string
		target            OsGuardTarget
		fleets            []domain.Fleet
		wantForwardsReset bool
	}{
		{
			name:              "When a live literal rollback completes cleanly it should reset forward state",
			target:            OsGuardTargetLiteral,
			fleets:            []domain.Fleet{guardedFleet("f1", "quay.io/org/os:v2")},
			wantForwardsReset: true,
		},
		{
			name:              "When an undo completes it should leave forward state alone",
			target:            OsGuardTargetPredicate,
			fleets:            []domain.Fleet{guardedFleet("f1", "quay.io/org/os:v2")},
			wantForwardsReset: false,
		},
		{
			name:   "When a literal rollback is blocked it should leave forward state alone",
			target: OsGuardTargetLiteral,
			fleets: []domain.Fleet{
				guardedFleet("f1", "quay.io/org/os:v2"),
				fleetWithImage("f2", `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`),
			},
			wantForwardsReset: false,
		},
		{
			name:   "When a literal rollback defers a repository-owned fleet it should leave forward state alone",
			target: OsGuardTargetLiteral,
			fleets: []domain.Fleet{
				resourceSyncOwnedFleet("f2", guardedOsImage("quay.io/org/os:v2")),
			},
			wantForwardsReset: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
				Version:     packageModeTemplateMigrationVersion,
				Phase:       packageModeMigrationComplete,
				Transformed: 12,
			})

			fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, tt.fleets...), domain.StatusOK())
			allowWrites(fleetSvc)

			task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(tt.target), testLogger())
			require.NoError(t, err)
			task.Poll(context.Background(), orgID)

			forward := checkpoints.storedMode(t, orgID, packageModeMigrationModeLive)
			if tt.wantForwardsReset {
				require.Equal(t, packageModeMigrationPending, forward.Phase)
				require.Zero(t, forward.Transformed)
			} else {
				require.Equal(t, packageModeMigrationComplete, forward.Phase)
				require.Equal(t, 12, forward.Transformed)
			}
		})
	}
}

func TestReverseLiteralRollbackStaysIncompleteWhenTheForwardResetFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	checkpoints.failKey(packageModeMigrationCheckpointKey(orgID, packageModeMigrationModeLive))

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("f1", "quay.io/org/os:v2")), domain.StatusOK())
	allowWrites(fleetSvc)

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
	require.Equal(t, packageModeMigrationRunning, stored.Phase,
		"a rollback whose forward reset failed must stay incomplete so the next poll retries it")
}

func TestReverseMigrationRecordsBlockersAndDefersRepositoryOwnedFleets(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	compound := `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`
	fleets := []domain.Fleet{
		fleetWithImage("blocked", compound),
		resourceSyncOwnedFleet("from-git", guardedOsImage("quay.io/org/os:v2")),
		resourceSyncOwnedFleet("from-git-plain", "quay.io/org/os:v2"),
		guardedFleet("ok", "quay.io/org/os:v2"),
	}

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleets...), domain.StatusOK())
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "ok", gomock.Any()).
		Return(&domain.Fleet{}, domain.StatusOK())

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
	require.Len(t, stored.Blocked, 1)
	require.Equal(t, "blocked", stored.Blocked[0].Name)
	require.NotEmpty(t, stored.Blocked[0].Reason)

	require.Len(t, stored.Deferred, 1, "only a repository-owned fleet that still needs an edit is deferred")
	require.Equal(t, "from-git", stored.Deferred[0].Name)
	require.Equal(t, 1, stored.Transformed)
}

func TestReverseMigrationDoesNotRecreateADeletedFleet(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("gone", "quay.io/org/os:v2")), domain.StatusOK())
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "gone", gomock.Any()).
		Return(nil, domain.Status{Code: http.StatusNotFound, Message: "not found"})

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
	require.Empty(t, stored.Retry, "a deleted fleet must not be retried or recreated")
	require.Zero(t, stored.Transformed)
}

func TestReverseMigrationRetriesAConflictingWrite(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, guardedFleet("busy", "quay.io/org/os:v2")), domain.StatusOK())
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "busy", gomock.Any()).
		Return(nil, domain.Status{Code: http.StatusConflict, Message: "resource version conflict"})

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
	require.Equal(t, []string{"busy"}, stored.Retry)
	require.NotEqual(t, packageModeMigrationComplete, stored.Phase)
}

func TestReverseMigrationSkipsFleetsAlreadyAtTheTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleets := []domain.Fleet{
		fleetWithImage("plain", "quay.io/org/os:v2"),
		fleetWithImage("none", ""),
	}
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleets...), domain.StatusOK())
	// No write expectation: nothing needs an edit.

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)
	task.Poll(context.Background(), orgID)

	stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
	require.Zero(t, stored.Transformed)
	require.Equal(t, packageModeMigrationComplete, stored.Phase)
}

func resourceSyncOwnedFleet(name, image string) domain.Fleet {
	fleet := fleetWithImage(name, image)
	fleet.Metadata.Owner = lo.ToPtr(domain.ResourceSyncKind + "/git-sync")
	return fleet
}

func TestRunToCompletionDrivesTheRunAndSummarizesIt(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	// Two pages, one write per poll, so the run needs several polls.
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, params domain.ListFleetsParams) (*domain.FleetList, domain.Status) {
			if params.Continue == nil {
				return fleetList(lo.ToPtr("p2"), guardedFleet("a", "quay.io/org/os:v2")), domain.StatusOK()
			}
			return fleetList(nil, guardedFleet("b", "quay.io/org/os:v2")), domain.StatusOK()
		}).AnyTimes()
	allowWrites(fleetSvc)

	config := reverseTestConfig(OsGuardTargetPredicate)
	config.BatchSize = 1
	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger())
	require.NoError(t, err)

	summary, err := task.RunToCompletion(context.Background(), orgID, 20)
	require.NoError(t, err)
	require.True(t, summary.Complete)
	require.Equal(t, 2, summary.Transformed)
	require.Greater(t, summary.Polls, 1, "a batch size of one must take more than one poll for two fleets")
	require.Empty(t, summary.Blocked)
}

func TestRunToCompletionReportsBlockersWithoutFailing(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil,
			fleetWithImage("blocked", `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`),
			resourceSyncOwnedFleet("from-git", guardedOsImage("quay.io/org/os:v2")),
		), domain.StatusOK()).AnyTimes()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)

	summary, err := task.RunToCompletion(context.Background(), orgID, 20)
	require.NoError(t, err)
	require.True(t, summary.Complete)
	require.Len(t, summary.Blocked, 1)
	require.Equal(t, "blocked", summary.Blocked[0].Name)
	require.Len(t, summary.Deferred, 1)
	require.Equal(t, domain.ResourceSyncKind+"/git-sync", summary.Deferred[0].Owner)
}

func TestRunToCompletionStopsWhenItCannotProgress(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	busy := guardedFleet("busy", "quay.io/org/os:v2")
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, busy), domain.StatusOK()).AnyTimes()
	fleetSvc.EXPECT().GetFleet(gomock.Any(), orgID, "busy", gomock.Any()).
		Return(&busy, domain.StatusOK()).AnyTimes()
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), orgID, "busy", gomock.Any()).
		Return(nil, domain.Status{Code: http.StatusConflict, Message: "conflict"}).AnyTimes()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(t, err)

	// The run must notice that a poll achieved nothing rather than spending its
	// whole poll budget on a fleet that never settles.
	summary, err := task.RunToCompletion(context.Background(), orgID, 50)
	require.Error(t, err)
	require.Contains(t, err.Error(), "stopped making progress")
	require.False(t, summary.Complete)
	require.Equal(t, []string{"busy"}, summary.Retrying)
	require.LessOrEqual(t, summary.Polls, 3, "a stalled run must stop as soon as a poll changes nothing")
}
