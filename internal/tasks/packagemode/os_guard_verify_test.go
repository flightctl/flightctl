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

func TestVerifyOsGuardsReportsSyntaxCountsAndBlockers(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	fleets := []domain.Fleet{
		fleetWithImage("plain", "quay.io/org/os:v2"),
		fleetWithImage("templated", "quay.io/org/os:{{ .metadata.labels.version }}"),
		fleetWithImage("none", ""),
		guardedFleet("helper", "quay.io/org/os:v2"),
		fleetWithImage("predicate", `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`),
		fleetWithImage("other", "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}"),
	}
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleets...), domain.StatusOK())

	report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetPredicate, 50)

	require.False(t, report.Incomplete)
	require.NoError(t, report.Err)
	require.Equal(t, 6, report.Scanned)
	require.Equal(t, 2, report.Counts[OsGuardSyntaxLiteral])
	require.Equal(t, 1, report.Counts[OsGuardSyntaxNoImage])
	require.Equal(t, 1, report.Counts[OsGuardSyntaxHelperGuard])
	require.Equal(t, 1, report.Counts[OsGuardSyntaxPredicateGuard])
	require.Equal(t, 1, report.Counts[OsGuardSyntaxOtherTemplate])

	// Only the fleet still calling the helper fails the predicate target.
	require.Len(t, report.Blockers, 1)
	require.Equal(t, "helper", report.Blockers[0].Name)
	require.False(t, report.Clean())
}

func TestVerifyOsGuardsAgainstTheLiteralTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	fleets := []domain.Fleet{
		fleetWithImage("plain", "quay.io/org/os:v2"),
		guardedFleet("helper", "quay.io/org/os:v2"),
		fleetWithImage("predicate", `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`),
		fleetWithImage("other", "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}"),
	}
	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, fleets...), domain.StatusOK())

	report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetLiteral, 50)

	// Every whole conditional, OS-mode or not, fails the pre-conditional shape.
	require.Len(t, report.Blockers, 3)
	names := []string{report.Blockers[0].Name, report.Blockers[1].Name, report.Blockers[2].Name}
	require.ElementsMatch(t, []string{"helper", "predicate", "other"}, names)
	require.False(t, report.Clean())
}

func TestVerifyOsGuardsIsCleanWhenEveryFleetSatisfiesTheTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil,
			fleetWithImage("plain", "quay.io/org/os:v2"),
			fleetWithImage("none", ""),
		), domain.StatusOK())

	report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetLiteral, 50)

	require.True(t, report.Clean())
	require.Empty(t, report.Blockers)
}

func TestVerifyOsGuardsReportsRepositoryOwnershipOnBlockers(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
		Return(fleetList(nil, resourceSyncOwnedFleet("from-git", guardedOsImage("quay.io/org/os:v2"))), domain.StatusOK())

	report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetLiteral, 50)

	require.Len(t, report.Blockers, 1)
	require.Equal(t, domain.ResourceSyncKind+"/git-sync", report.Blockers[0].Owner)
	require.False(t, report.Clean(), "a fleet left to its repository is not a clean verification")
}

func TestVerifyOsGuardsFollowsEveryPage(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	gomock.InOrder(
		fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
			Return(fleetList(lo.ToPtr("page2"), fleetWithImage("a", "quay.io/org/os:v2")), domain.StatusOK()),
		fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
			Return(fleetList(nil, guardedFleet("b", "quay.io/org/os:v2")), domain.StatusOK()),
	)

	report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetPredicate, 1)

	require.Equal(t, 2, report.Scanned)
	require.Len(t, report.Blockers, 1)
	require.Equal(t, "b", report.Blockers[0].Name)
}

func TestVerifyOsGuardsReportsAnIncompleteRead(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fleetservice.MockService, uuid.UUID)
	}{
		{
			name: "When listing fails it should report an incomplete read",
			setup: func(fleetSvc *fleetservice.MockService, orgID uuid.UUID) {
				fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
					Return(nil, domain.Status{Code: http.StatusInternalServerError, Message: "boom"})
			},
		},
		{
			name: "When the continuation token does not advance it should report an incomplete read",
			setup: func(fleetSvc *fleetservice.MockService, orgID uuid.UUID) {
				fleetSvc.EXPECT().ListFleets(gomock.Any(), orgID, gomock.Any()).
					Return(fleetList(lo.ToPtr("same"), fleetWithImage("a", "quay.io/org/os:v2")), domain.StatusOK()).AnyTimes()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleetSvc := fleetservice.NewMockService(ctrl)
			orgID := uuid.New()
			tt.setup(fleetSvc, orgID)

			report := VerifyOsGuards(context.Background(), fleetSvc, orgID, OsGuardTargetPredicate, 1)

			require.True(t, report.Incomplete)
			require.Error(t, report.Err)
			require.False(t, report.Clean(), "an incomplete read must never verify clean")
		})
	}
}

func TestVerifyOsGuardsStopsOnCancellation(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetSvc := fleetservice.NewMockService(ctrl)
	orgID := uuid.New()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report := VerifyOsGuards(ctx, fleetSvc, orgID, OsGuardTargetPredicate, 1)

	require.True(t, report.Incomplete)
	require.Error(t, report.Err)
	require.False(t, report.Clean())
}
