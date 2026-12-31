package instance

import (
	"context"
	"errors"
	"fmt"

	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// DeviceReportStore is the child-side persistence used by the instance
// reporter. It reads dirty report state and the flattened all_devices
// projection, and advances acknowledgements with compare-and-swap semantics.
type DeviceReportStore interface {
	ListDirtyDeviceReportStates(ctx context.Context, orgID uuid.UUID, afterFingerprint string, limit int) ([]model.DeviceReportState, error)
	GetFederatedDevice(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error)
	AcknowledgeDeviceReport(ctx context.Context, orgID uuid.UUID, fingerprint string, token int64) (bool, error)
}

var _ DeviceReportStore = (*InstanceStore)(nil)

// ListDirtyDeviceReportStates returns report rows whose current token has not
// been acknowledged. The keyset cursor keeps a large backlog from starving
// devices behind a page of rows that are temporarily backing off.
func (s *InstanceStore) ListDirtyDeviceReportStates(ctx context.Context, orgID uuid.UUID, afterFingerprint string, limit int) ([]model.DeviceReportState, error) {
	if limit <= 0 {
		limit = 1000
	}
	query := store.DB(ctx, s.dbHandler).
		Where("org_id = ? AND (acked_token IS NULL OR acked_token <> current_token)", orgID).
		Order("fingerprint ASC").
		Limit(limit)
	if afterFingerprint != "" {
		query = query.Where("fingerprint > ?", afterFingerprint)
	}
	var states []model.DeviceReportState
	if err := query.Find(&states).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return states, nil
}

// GetFederatedDevice returns the flattened projection stored in all_devices.
// It returns nil when the row no longer exists.
func (s *InstanceStore) GetFederatedDevice(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error) {
	var device model.FederatedDevice
	result := store.DB(ctx, s.dbHandler).
		Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).
		Take(&device)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, store.ErrorFromGormError(result.Error)
	}
	return &device, nil
}

// AcknowledgeDeviceReport advances acked_token only when the row still has
// the token that was sent. A device changed while the report was in flight
// therefore remains dirty and is sent again. Reapplying a lost
// acknowledgement is safe because an already-acknowledged token is a no-op.
func (s *InstanceStore) AcknowledgeDeviceReport(ctx context.Context, orgID uuid.UUID, fingerprint string, token int64) (bool, error) {
	if token < 0 {
		return false, fmt.Errorf("acknowledged token must not be negative")
	}
	result := store.DB(ctx, s.dbHandler).
		Model(&model.DeviceReportState{}).
		Where("org_id = ? AND fingerprint = ? AND current_token = ? AND (acked_token IS NULL OR acked_token < ?)",
			orgID, fingerprint, token, token).
		Update("acked_token", token)
	if result.Error != nil {
		return false, store.ErrorFromGormError(result.Error)
	}
	return result.RowsAffected > 0, nil
}
