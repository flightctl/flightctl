package fleet

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/google/uuid"
)

type Service interface {
	CreateFleet(ctx context.Context, orgId uuid.UUID, fleet domain.Fleet) (*domain.Fleet, domain.Status)
	ListFleets(ctx context.Context, orgId uuid.UUID, params domain.ListFleetsParams) (*domain.FleetList, domain.Status)
	GetFleet(ctx context.Context, orgId uuid.UUID, name string, params domain.GetFleetParams) (*domain.Fleet, domain.Status)
	ReplaceFleet(ctx context.Context, orgId uuid.UUID, name string, fleet domain.Fleet, enforceOwnership bool) (*domain.Fleet, domain.Status)
	// ReplaceFleetRequireExisting updates a fleet that must already exist. If
	// the fleet was deleted between the caller's read and this write, it
	// returns StatusResourceNotFound and leaves the store unchanged. It is
	// used by background migration tasks that must never re-create a fleet
	// that an operator intentionally removed.
	ReplaceFleetRequireExisting(ctx context.Context, orgId uuid.UUID, name string, fleet domain.Fleet) (*domain.Fleet, domain.Status)
	DeleteFleet(ctx context.Context, orgId uuid.UUID, name string, enforceOwnership bool) domain.Status
	GetFleetStatus(ctx context.Context, orgId uuid.UUID, name string) (*domain.Fleet, domain.Status)
	ReplaceFleetStatus(ctx context.Context, orgId uuid.UUID, name string, fleet domain.Fleet) (*domain.Fleet, domain.Status)
	PatchFleet(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest, enforceOwnership bool) (*domain.Fleet, domain.Status)
	ListFleetRolloutDeviceSelection(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, domain.Status)
	ListDisruptionBudgetFleets(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, domain.Status)
	UpdateFleetConditions(ctx context.Context, orgId uuid.UUID, name string, conditions []domain.Condition) domain.Status
	UpdateFleetAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string) domain.Status
	SetDeltaPrepareIdentity(ctx context.Context, orgId uuid.UUID, name string, sourceResourceVersion, sourceGeneration int64) (bool, domain.Status)
	ReplaceFleetRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, templateSpec *domain.DeviceSpec) (firmware.RepositoryRefsOutcome, domain.Status)
	GetFleetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, domain.Status)
	StopFleetApplication(ctx context.Context, orgId uuid.UUID, name string, appName string) (*domain.Fleet, domain.Status)
	StartFleetApplication(ctx context.Context, orgId uuid.UUID, name string, appName string) (*domain.Fleet, domain.Status)
	// MutateFleetOsImage atomically locks a fleet row, calls mutate under the
	// lock to decide whether and how to transform the OS image, and persists
	// the narrow change. When mutate returns write=false or the new image
	// equals the current one, no write occurs and the returned fleet is nil.
	// The event callback fires only on a real write.
	MutateFleetOsImage(ctx context.Context, orgId uuid.UUID, name string,
		mutate func(fleet *domain.Fleet) (newImage string, write bool),
	) (*domain.Fleet, domain.Status)
	// UnsetOwner clears fleet ownership for the given owner string. Joins an
	// active store transaction from ctx when present (e.g. ResourceSync delete cascade).
	UnsetOwner(ctx context.Context, orgId uuid.UUID, owner string) error
}
