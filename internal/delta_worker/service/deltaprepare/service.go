package deltaprepare

import (
	"context"

	"github.com/flightctl/flightctl/internal/delta_worker/model"
	deltagenerationstore "github.com/flightctl/flightctl/internal/delta_worker/store/deltageneration"
	deltapreparestore "github.com/flightctl/flightctl/internal/delta_worker/store/deltaprepare"
	"github.com/google/uuid"
)

type Service interface {
	CreateDeltaPrepare(ctx context.Context, prepare *model.DeltaPrepare) error
	CreateOrReplaceWaitingDeltaPrepare(ctx context.Context, prepare *model.DeltaPrepare) (deltapreparestore.PrepareAdmission, error)
	GetDeltaPrepareByID(ctx context.Context, id uuid.UUID, opts ...deltapreparestore.PrepareGetOption) (*model.DeltaPrepare, error)
	GetLatestDeltaPrepareForResource(ctx context.Context, orgID uuid.UUID, kind, name string, objectUID *uuid.UUID, opts ...deltapreparestore.PrepareGetOption) (*model.DeltaPrepare, error)
	ListDeltaPrepares(ctx context.Context, ids []uuid.UUID) ([]model.DeltaPrepare, error)
	UpdateDeltaPrepare(ctx context.Context, expectedResourceVersion int64, prepare *model.DeltaPrepare) (*model.DeltaPrepare, error)
	DecrementPendingGenerationsForGeneration(ctx context.Context, key deltagenerationstore.GenerationKey, expectedStatus string) ([]deltapreparestore.PrepareProgress, error)
	SetDeltaPreparingStatus(ctx context.Context, prepare *model.DeltaPrepare, completed, total int) error
	ClearDeltaPreparingStatus(ctx context.Context, orgID uuid.UUID, kind, name string) error
}
