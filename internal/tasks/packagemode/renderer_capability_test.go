package packagemode

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/renderercapability"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// countingGate records how often the task consulted it.
type countingGate struct {
	enabled bool
	asked   int
}

func (g *countingGate) Assess(context.Context, string) renderercapability.Assessment {
	g.asked++
	if g.enabled {
		return renderercapability.Assessment{Enabled: true}
	}
	return renderercapability.Assessment{Enabled: false, Reason: "a renderer did not report support"}
}

func (g *countingGate) Enabled(ctx context.Context, capability string) bool {
	return g.Assess(ctx, capability).Enabled
}

// TestForwardMigrationDoesNotStartWhileRenderersCannotEvaluateTheGuard is the
// pause requirement: a closed gate stops the run before it reads a
// checkpoint, lists a fleet or writes anything.
func TestForwardMigrationDoesNotStartWhileRenderersCannotEvaluateTheGuard(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	// Any read, list or write would fail the test: the mock is given no
	// expectations at all.
	checkpoints := newFakeCheckpoints()
	gate := &countingGate{enabled: false}

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithRendererCapabilityGate(gate))
	require.NoError(t, err)

	task.Poll(context.Background(), uuid.New())

	require.Equal(t, 1, gate.asked, "the gate is read once per poll")
	require.Zero(t, checkpoints.writes, "a paused run writes no checkpoint")
	require.Empty(t, checkpoints.values, "a paused run leaves recorded progress untouched")
}

// TestForwardMigrationResumesOnceEveryRendererSupportsTheGuard shows the pause
// is not sticky: no operator action turns the run back on.
func TestForwardMigrationResumesOnceEveryRendererSupportsTheGuard(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	gate := &countingGate{enabled: false}
	orgID := uuid.New()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithRendererCapabilityGate(gate))
	require.NoError(t, err)

	task.Poll(context.Background(), orgID)
	require.Zero(t, checkpoints.writes)

	// The rollout completes; nothing else changes.
	gate.enabled = true
	fleetSvc.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&domain.FleetList{}, domain.StatusOK()).AnyTimes()

	task.Poll(context.Background(), orgID)
	require.NotZero(t, checkpoints.writes, "the run proceeds on its own once the gate opens")
}

// TestReverseMigrationIsNotHeldBackByTheGate covers the rollback path: it
// removes calls to the helper, which is exactly what a deployment that cannot
// evaluate it needs, so a closed gate must not stop it.
func TestReverseMigrationIsNotHeldBackByTheGate(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	fleetSvc.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&domain.FleetList{}, domain.StatusOK()).AnyTimes()
	checkpoints := newFakeCheckpoints()
	gate := &countingGate{enabled: false}

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints,
		reverseTestConfig(OsGuardTargetPredicate), testLogger(),
		WithRendererCapabilityGate(gate))
	require.NoError(t, err)

	task.Poll(context.Background(), uuid.New())

	require.Zero(t, gate.asked, "a reverse run does not ask about a capability it is removing")
	require.NotZero(t, checkpoints.writes, "the rollback runs while the gate is closed")
}

// TestForwardMigrationWithoutAGateStillRunsBecauseAdmissionEnforcesTheRule
// records the layering: the task-level gate is an optimization, and the fleet
// service is what actually refuses a write.
func TestForwardMigrationWithoutAGateStillRuns(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	fleetSvc.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&domain.FleetList{}, domain.StatusOK()).AnyTimes()
	checkpoints := newFakeCheckpoints()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger())
	require.NoError(t, err)

	task.Poll(context.Background(), uuid.New())
	require.NotZero(t, checkpoints.writes)
}

// TestForwardMigrationSurvivesLosingReadinessBeforeAWrite covers the race the
// poll-time check cannot close: the gate is open when the poll starts and the
// last renderer of an older build appears before the write lands. The fleet
// service refuses the write, which must leave the run resumable rather than
// recorded as finished.
func TestForwardMigrationSurvivesLosingReadinessBeforeAWrite(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fleetList(nil, fleetWithImage("f", "quay.io/org/img:1")), domain.StatusOK()).AnyTimes()
	// What the fleet service does once the gate has closed under it.
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, domain.StatusBadRequest("not every running renderer supports this yet")).AnyTimes()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithRendererCapabilityGate(&countingGate{enabled: true}))
	require.NoError(t, err)

	task.Poll(context.Background(), orgID)

	stored := checkpoints.stored(t, orgID)
	require.NotEqual(t, packageModeMigrationComplete, stored.Phase,
		"a refused write must not let the run record itself as finished")
	require.Contains(t, stored.Retry, "f", "the fleet owes another attempt")
	require.Zero(t, stored.Transformed, "nothing was rewritten")
}

// TestForwardMigrationResumesTheSameProgressAfterThePause shows the pause and
// the refusal leave one resumable run rather than restarting it.
func TestForwardMigrationResumesTheSameProgressAfterThePause(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	checkpoints := newFakeCheckpoints()
	orgID := uuid.New()
	gate := &countingGate{enabled: true}

	fleetSvc.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fleetList(nil, fleetWithImage("f", "quay.io/org/img:1")), domain.StatusOK()).AnyTimes()
	fleetSvc.EXPECT().ReplaceFleetRequireExisting(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, domain.StatusBadRequest("not every running renderer supports this yet")).AnyTimes()

	task, err := NewPackageModeFleetTemplateMigrationTask(fleetSvc, checkpoints, migrationTestConfig(), testLogger(),
		WithRendererCapabilityGate(gate))
	require.NoError(t, err)

	task.Poll(context.Background(), orgID)
	afterRefusal := checkpoints.stored(t, orgID)
	writes := checkpoints.writes

	// The older renderer is now visible, so the next poll does not even start.
	gate.enabled = false
	task.Poll(context.Background(), orgID)

	require.Equal(t, writes, checkpoints.writes, "a paused poll writes no checkpoint")
	require.Equal(t, afterRefusal, checkpoints.stored(t, orgID), "recorded progress is untouched")
}
