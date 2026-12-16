package device

import (
	"context"
	"errors"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
)

func (s *DeviceStore) ListDeviceKeysForEndpointBackfill(ctx context.Context, cutoff time.Time, after *domain.DeviceKey, limit int) ([]domain.DeviceKey, error) {
	if limit <= 0 {
		return nil, errors.New("endpoint backfill page limit must be positive")
	}
	var page []domain.DeviceKey
	q := s.getDB(ctx).Model(&model.Device{}).Select("org_id, name").
		Where("created_at <= ? AND spec IS NOT NULL", cutoff).Order("org_id, name").Limit(limit)
	if after != nil {
		q = q.Where("(org_id, name) > (?, ?)", after.OrgID, after.Name)
	}
	if err := q.Find(&page).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return page, nil
}
