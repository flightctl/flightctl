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
			expectOsImageMutation(fleetSvc, orgID, "f1", fleetWithImage("f1", tt.image), domain.StatusOK(), &written)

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
	// No MutateFleetOsImage expectation: a dry run must not write.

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
	expectOsImageMutation(fleetSvc, orgID, "ok", guardedFleet("ok", "quay.io/org/os:v2"), domain.StatusOK(), nil)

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
	expectOsImageMutation(fleetSvc, orgID, "gone", guardedFleet("gone", "quay.io/org/os:v2"),
		domain.Status{Code: http.StatusNotFound, Message: "not found"}, nil)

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
	expectOsImageMutation(fleetSvc, orgID, "busy", guardedFleet("busy", "quay.io/org/os:v2"),
		domain.Status{Code: http.StatusConflict, Message: "resource version conflict"}, nil)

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
	fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, "busy", gomock.Any()).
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

// A poll whose single write goes to a conflicting retry leaves the durable
// state untouched, because the scan phase never runs. That is not a stall: the
// next poll leads with the scan and can reach the fleets still pending.
func TestRunToCompletionReachesPendingFleetsBehindAConflictingRetry(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	busy := guardedFleet("busy", "quay.io/org/os:v2")
	healthy1 := guardedFleet("healthy1", "quay.io/org/os:v2")
	healthy2 := guardedFleet("healthy2", "quay.io/org/os:v2")

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, busy, healthy1, healthy2), domain.StatusOK()).AnyTimes()
	for _, fleet := range []domain.Fleet{busy, healthy1, healthy2} {
		fleetSvc.EXPECT().GetFleet(gomock.Any(), orgID, *fleet.Metadata.Name, gomock.Any()).
			Return(&fleet, domain.StatusOK()).AnyTimes()
	}

	fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, "busy", gomock.Any()).
		Return(nil, domain.Status{Code: http.StatusConflict, Message: "conflict"}).AnyTimes()

	written := map[string]string{}
	for _, name := range []string{"healthy1", "healthy2"} {
		fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, name, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ uuid.UUID, fleetName string,
				mutate func(*domain.Fleet) (string, bool),
			) (*domain.Fleet, domain.Status) {
				locked := guardedFleet(fleetName, "quay.io/org/os:v2")
				newImage, write := mutate(&locked)
				if !write {
					return nil, domain.StatusOK()
				}
				written[fleetName] = newImage
				result := guardedFleet(fleetName, "quay.io/org/os:v2")
				result.Spec.Template.Spec.Os.Image = newImage
				return &result, domain.StatusOK()
			}).AnyTimes()
	}

	// One write per poll, so a poll spent on the conflicting retry cannot also
	// run its scan phase.
	config := reverseTestConfig(OsGuardTargetLiteral)
	config.BatchSize = 1

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, config, testLogger())
	require.NoError(t, err)

	summary, err := task.RunToCompletion(context.Background(), orgID, 20)

	// Assert the outcome instead of discarding it: a swallowed error here
	// would hide the very regression this test exists for, a run stopped
	// early while healthy fleets were still waiting.
	//
	// busy conflicts on every attempt, and the listing fixture keeps
	// returning all three fleets in their original guarded shape, so the run
	// legitimately never reaches completion and ends by exhausting its poll
	// budget. It must not end by being declared stalled, which is what would
	// happen if a single unproductive retry-first poll were taken as proof
	// that the run cannot progress.
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not finish within 20 polls")
	require.NotContains(t, err.Error(), "stopped making progress",
		"the run must not be called stalled while it is still writing healthy fleets")

	require.Equal(t, "quay.io/org/os:v2", written["healthy1"],
		"a healthy fleet must be rolled back even though another fleet keeps conflicting")
	require.Equal(t, "quay.io/org/os:v2", written["healthy2"],
		"the run must not stop before the second healthy fleet is reached")
	require.Contains(t, summary.Retrying, "busy", "the conflicting fleet must stay queued")
}

// expectOsImageMutation mocks MutateFleetOsImage the way the store implements
// it (internal/store/fleet/store.go GuardOsImage): the row is locked first, the
// callback sees only that locked row, and the persisted fleet is the locked row
// with nothing but its OS image replaced. A row that is gone is reported before
// the callback runs; a conflict is reported after it.
//
// Mocking the real contract is the point: the reverse rewrite re-derives its
// decision inside this callback, so a mock that ignored it would not exercise
// the behaviour under test.
func expectOsImageMutation(
	fleetSvc *fleetservice.MockService,
	orgID uuid.UUID,
	name string,
	locked domain.Fleet,
	status domain.Status,
	written *string,
) *gomock.Call {
	return fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, name, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string,
			mutate func(*domain.Fleet) (string, bool),
		) (*domain.Fleet, domain.Status) {
			if status.Code == http.StatusNotFound {
				return nil, status
			}

			// The callback gets its own copy of the OS spec, as the store
			// hands it a clone it cannot write through.
			view := locked
			if locked.Spec.Template.Spec.Os != nil {
				osView := *locked.Spec.Template.Spec.Os
				view.Spec.Template.Spec.Os = &osView
			}
			newImage, write := mutate(&view)

			if status.Code >= http.StatusBadRequest {
				return nil, status
			}
			if !write {
				return nil, domain.StatusOK()
			}

			result := locked
			osSpec := *locked.Spec.Template.Spec.Os
			osSpec.Image = newImage
			result.Spec.Template.Spec.Os = &osSpec
			if written != nil {
				*written = newImage
			}
			return &result, domain.StatusOK()
		})
}

// The reverse rewrite selects candidates from a listing, but the row can
// change before the write takes its lock. Every decision must therefore be
// taken again from the locked row, and nothing from the listing copy may be
// written back.
func TestReverseMigrationRewritesFromTheLockedRow(t *testing.T) {
	const listed = "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}"

	tests := []struct {
		name        string
		locked      func() domain.Fleet
		wantWritten string
		wantWrite   bool
	}{
		{
			name: "When the locked row carries a different image it should rewrite that image",
			locked: func() domain.Fleet {
				return guardedFleet("f1", "quay.io/org/os:v9")
			},
			wantWritten: "quay.io/org/os:v9",
			wantWrite:   true,
		},
		{
			name: "When the locked row already satisfies the target it should not be rewritten",
			locked: func() domain.Fleet {
				return fleetWithImage("f1", "quay.io/org/os:v2")
			},
		},
		{
			name: "When the locked row became repository-owned it should not be rewritten",
			locked: func() domain.Fleet {
				return resourceSyncOwnedFleet("f1", listed)
			},
		},
		{
			name: "When the locked row has no OS image it should not be rewritten",
			locked: func() domain.Fleet {
				return fleetWithImage("f1", "")
			},
		},
		{
			name: "When the locked row is a shape the rewrite cannot undo it should not be rewritten",
			locked: func() domain.Fleet {
				return fleetWithImage("f1", "{{ if deviceHasImageMode }}{{ if $.metadata.labels.tier }}a.io/o/i:1{{ end }}{{ end }}")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			// The listing offers a candidate that does need rewriting, so the
			// write is reached and the locked row decides the outcome.
			fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, fleetWithImage("f1", listed)), domain.StatusOK())

			var written string
			expectOsImageMutation(fleetSvc, orgID, "f1", tt.locked(), domain.StatusOK(), &written)

			task, err := NewPackageModeFleetTemplateMigrationTask(
				fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
			require.NoError(err)
			task.Poll(context.Background(), orgID)

			stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
			if tt.wantWrite {
				require.Equal(tt.wantWritten, written,
					"the new image must be derived from the locked row, not the listing copy")
				require.Equal(1, stored.Transformed)
			} else {
				require.Empty(written, "a locked row that no longer needs the rewrite must not be written")
				require.Zero(stored.Transformed, "nothing was written, so nothing was transformed")
			}
			require.Empty(stored.Retry, "a declined write is not a failure to retry")
		})
	}
}

// The listing copy carries a whole spec and metadata read before the lock.
// Only the OS image may reach the store, so a fleet deleted and recreated
// under the same name cannot have the earlier incarnation's spec or metadata
// written over it.
func TestReverseMigrationSendsOnlyTheOsImageToTheStore(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	// What the listing saw: an old incarnation with its own labels.
	stale := guardedFleet("f1", "quay.io/org/os:stale")
	stale.Metadata.Labels = &map[string]string{"incarnation": "old"}

	// What the lock actually finds: a recreated fleet, same name, new content.
	fresh := guardedFleet("f1", "quay.io/org/os:fresh")
	fresh.Metadata.Labels = &map[string]string{"incarnation": "new"}

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, stale), domain.StatusOK())

	var seenLabels map[string]string
	var newImage string
	fleetSvc.EXPECT().MutateFleetOsImage(gomock.Any(), orgID, "f1", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string,
			mutate func(*domain.Fleet) (string, bool),
		) (*domain.Fleet, domain.Status) {
			view := fresh
			osView := *fresh.Spec.Template.Spec.Os
			view.Spec.Template.Spec.Os = &osView
			image, write := mutate(&view)
			require.True(write)
			newImage = image
			seenLabels = lo.FromPtr(view.Metadata.Labels)
			return &fresh, domain.StatusOK()
		})

	task, err := NewPackageModeFleetTemplateMigrationTask(
		fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
	require.NoError(err)
	task.Poll(context.Background(), orgID)

	require.Equal("quay.io/org/os:fresh", newImage,
		"the written image must come from the locked row, not the stale listing copy")
	require.Equal("new", seenLabels["incarnation"],
		"the callback must see the locked row's metadata")
	require.NotContains(newImage, "stale")
}

// The listing only selects candidates; the locked row decides. When the
// locked row turns out to belong to a repository, or to have a shape this
// operation cannot change, that outcome has to reach the durable blocker and
// deferred records. Completion clears the forward migration's progress only
// while both are empty, so losing the outcome would reset the forward state
// while a guard is still in place.
func TestReverseLockedOutcomeReachesDurableStateAndHoldsTheForwardReset(t *testing.T) {
	const listed = "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}"

	tests := []struct {
		name              string
		locked            func() domain.Fleet
		wantDeferred      int
		wantBlocked       int
		wantTransformed   int
		wantForwardsReset bool
	}{
		{
			name:              "When the locked row became repository-owned it should be deferred and hold the reset",
			locked:            func() domain.Fleet { return resourceSyncOwnedFleet("f1", listed) },
			wantDeferred:      1,
			wantForwardsReset: false,
		},
		{
			name: "When the locked row has a shape the rollback cannot change it should be blocked and hold the reset",
			locked: func() domain.Fleet {
				return fleetWithImage("f1", `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`)
			},
			wantBlocked:       1,
			wantForwardsReset: false,
		},
		{
			name: "When the locked row owner cannot be parsed it should be blocked and hold the reset",
			locked: func() domain.Fleet {
				f := guardedFleet("f1", "quay.io/org/os:v2")
				f.Metadata.Owner = lo.ToPtr("not-an-owner")
				return f
			},
			wantBlocked:       1,
			wantForwardsReset: false,
		},
		{
			// Harmless: nothing was needed by the time the row was locked, so
			// no guard remains and the reset must still happen.
			name:              "When the locked row is already at the target it should be a harmless no-op and still reset",
			locked:            func() domain.Fleet { return fleetWithImage("f1", "quay.io/org/os:v2") },
			wantForwardsReset: true,
		},
		{
			name:              "When the locked row has no OS image it should be a harmless no-op and still reset",
			locked:            func() domain.Fleet { return fleetWithImage("f1", "") },
			wantForwardsReset: true,
		},
		{
			name:              "When the locked row is rewritten it should count as transformed and still reset",
			locked:            func() domain.Fleet { return guardedFleet("f1", "quay.io/org/os:v2") },
			wantTransformed:   1,
			wantForwardsReset: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			checkpoints := newFakeCheckpoints()
			orgID := uuid.New()

			checkpoints.seedMode(t, orgID, packageModeMigrationModeLive, packageModeMigrationCheckpoint{
				Version:     packageModeTemplateMigrationVersion,
				Phase:       packageModeMigrationComplete,
				Transformed: 12,
			})

			// The listing always offers a candidate that needs the rewrite, so
			// the write is reached and only the locked row decides.
			fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
				Return(fleetList(nil, fleetWithImage("f1", listed)), domain.StatusOK())
			expectOsImageMutation(fleetSvc, orgID, "f1", tt.locked(), domain.StatusOK(), nil)

			task, err := NewPackageModeFleetTemplateMigrationTask(
				fleetSvc, checkpoints, reverseTestConfig(OsGuardTargetLiteral), testLogger())
			require.NoError(err)
			task.Poll(context.Background(), orgID)

			stored := checkpoints.storedMode(t, orgID, reverseModeName(OsGuardTargetLiteral, false))
			require.Len(stored.Deferred, tt.wantDeferred, "durable deferred records")
			require.Len(stored.Blocked, tt.wantBlocked, "durable blocker records")
			require.Equal(tt.wantTransformed, stored.Transformed)
			require.Empty(stored.Retry, "a declined write is not a transient failure")
			if tt.wantDeferred > 0 {
				require.Equal("f1", stored.Deferred[0].Name)
				require.NotEmpty(stored.Deferred[0].Owner)
			}
			if tt.wantBlocked > 0 {
				require.Equal("f1", stored.Blocked[0].Name)
				require.NotEmpty(stored.Blocked[0].Reason)
			}

			forward := checkpoints.storedMode(t, orgID, packageModeMigrationModeLive)
			if tt.wantForwardsReset {
				require.Equal(packageModeMigrationPending, forward.Phase,
					"no guard remains, so the forward pass must be allowed to run again")
				require.Zero(forward.Transformed)
			} else {
				require.Equal(packageModeMigrationComplete, forward.Phase,
					"a guard still remains, so forward progress must not be cleared")
				require.Equal(12, forward.Transformed)
			}
		})
	}
}
