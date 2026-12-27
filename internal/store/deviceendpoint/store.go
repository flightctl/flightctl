package deviceendpoint

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const OCI = "oci"

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) *Store { return &Store{db: db} }

func (s *Store) InitialMigration(ctx context.Context) error {
	db := store.DB(ctx, s.db)
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS device_endpoints (
			org_id uuid NOT NULL,
			device_name text NOT NULL,
			type text NOT NULL,
			endpoint text NOT NULL,
			PRIMARY KEY (org_id, device_name, type, endpoint)
		)`).Error; err != nil {
		return err
	}
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS device_endpoints_lookup_idx ON device_endpoints (org_id, type, endpoint, device_name)`).Error; err != nil {
		return err
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS device_endpoint_discoveries (
			org_id uuid NOT NULL,
			device_name text NOT NULL,
			type text NOT NULL,
			attempt uuid NOT NULL,
			PRIMARY KEY (org_id, device_name, type)
		)`).Error; err != nil {
		return err
	}
	for _, table := range []string{"device_endpoints", "device_endpoint_discoveries"} {
		if err := schema.AddReferenceColumn(db, table, "device_uid"); err != nil {
			return err
		}
	}
	return nil
}

// CheckReady verifies that both relations needed to record endpoint discovery exist.
func (s *Store) CheckReady(ctx context.Context) error {
	return store.DB(ctx, s.db).Exec(`SELECT 1 FROM device_endpoints, device_endpoint_discoveries LIMIT 0`).Error
}

type deviceEndpoint struct {
	OrgID      uuid.UUID
	DeviceName string
	DeviceUID  uuid.UUID
	Type       string
	Endpoint   string
}

// ListDevices pages the distinct devices matching any of the endpoints, by name.
func (s *Store) ListDevices(ctx context.Context, orgID uuid.UUID, kind string, endpoints []string, after string, limit int) ([]domain.ObjectReference, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("device endpoint page limit must be positive")
	}
	if len(endpoints) == 0 {
		return nil, nil
	}
	var rows []deviceEndpoint
	result := store.DB(ctx, s.db).Model(&deviceEndpoint{}).
		Where("org_id = ? AND type = ? AND endpoint IN ? AND device_name > ?", orgID, kind, endpoints, after).
		Distinct("device_name", "device_uid").Order("device_name ASC").Limit(limit).Find(&rows)
	return lo.Map(rows, func(row deviceEndpoint, _ int) domain.ObjectReference {
		return domain.ObjectReference{Kind: domain.DeviceKind, Name: row.DeviceName, Uid: model.UIDToAPI(row.DeviceUID)}
	}), store.ErrorFromGormError(result.Error)
}

// Begin seeds known endpoints and supersedes any older attempt for this device and type.
// A nil UUID means the sampled device inputs are obsolete.
func (s *Store) Begin(ctx context.Context, orgID uuid.UUID, device *domain.Device, kind string, seeds []string) (uuid.UUID, error) {
	var attempt uuid.UUID
	err := store.RunInTransaction(ctx, s.db, func(tx *gorm.DB) error {
		current, err := lockCurrentDevice(tx, orgID, device)
		if err != nil || current == nil {
			return err
		}
		attempt = uuid.New()
		if err := tx.Exec(`INSERT INTO device_endpoint_discoveries (org_id, device_name, device_uid, type, attempt)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT (org_id, device_name, type) DO UPDATE SET attempt = EXCLUDED.attempt`,
			orgID, current.Name, current.UID, kind, attempt).Error; err != nil {
			return err
		}
		return addEndpoints(tx, current, kind, seeds)
	})
	return attempt, err
}

// Record adds positively identified endpoints. A complete discovery also prunes stale entries.
func (s *Store) Record(ctx context.Context, orgID uuid.UUID, device *domain.Device, kind string, attempt uuid.UUID, endpoints []string, complete bool) error {
	return store.RunInTransaction(ctx, s.db, func(tx *gorm.DB) error {
		current, err := lockCurrentDevice(tx, orgID, device)
		if err != nil || current == nil {
			return err
		}
		var active int
		result := tx.Raw(`SELECT 1 FROM device_endpoint_discoveries WHERE org_id = ? AND device_uid = ? AND type = ? AND attempt = ?`,
			orgID, current.UID, kind, attempt).Scan(&active)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if complete {
			stale := tx.Where("org_id = ? AND device_uid = ? AND type = ?", orgID, current.UID, kind)
			if len(endpoints) > 0 {
				stale = stale.Where("endpoint NOT IN ?", endpoints)
			}
			if err := stale.Delete(&deviceEndpoint{}).Error; err != nil {
				return err
			}
		}
		return addEndpoints(tx, current, kind, endpoints)
	})
}

// lockCurrentDevice returns nil if the device is not the current one.
func lockCurrentDevice(tx *gorm.DB, orgID uuid.UUID, device *domain.Device) (*model.Device, error) {
	// Serialize index writes with changes to the desired spec and physical device deletion.
	meta := device.Metadata
	var current model.Device
	result := tx.Raw(`SELECT uid, org_id, name FROM devices WHERE org_id = ? AND name = ? AND deleted_at IS NULL
		AND created_at = ? AND generation IS NOT DISTINCT FROM ? AND COALESCE(owner, '') = ? FOR UPDATE`,
		orgID, lo.FromPtr(meta.Name), meta.CreationTimestamp, meta.Generation, lo.FromPtr(meta.Owner)).Scan(&current)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	if meta.Uid != nil && *meta.Uid != current.UID.String() {
		return nil, nil
	}
	return &current, nil
}

func addEndpoints(tx *gorm.DB, device *model.Device, kind string, endpoints []string) error {
	if len(endpoints) == 0 {
		return nil
	}
	rows := make([]deviceEndpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		rows = append(rows, deviceEndpoint{OrgID: device.OrgID, DeviceName: device.Name, DeviceUID: device.UID, Type: kind, Endpoint: endpoint})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error
}
