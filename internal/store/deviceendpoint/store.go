package deviceendpoint

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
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
			PRIMARY KEY (org_id, device_name, type, endpoint),
			FOREIGN KEY (org_id, device_name) REFERENCES devices (org_id, name) ON DELETE CASCADE
		)`).Error; err != nil {
		return err
	}
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS device_endpoints_lookup_idx ON device_endpoints (org_id, type, endpoint, device_name)`).Error; err != nil {
		return err
	}
	return db.Exec(`CREATE TABLE IF NOT EXISTS device_endpoint_discoveries (
			org_id uuid NOT NULL,
			device_name text NOT NULL,
			type text NOT NULL,
			attempt uuid NOT NULL,
			PRIMARY KEY (org_id, device_name, type),
			FOREIGN KEY (org_id, device_name) REFERENCES devices (org_id, name) ON DELETE CASCADE
		)`).Error
}

// CheckReady verifies that both relations needed to record endpoint discovery exist.
func (s *Store) CheckReady(ctx context.Context) error {
	return store.DB(ctx, s.db).Exec(`SELECT 1 FROM device_endpoints, device_endpoint_discoveries LIMIT 0`).Error
}

type deviceEndpoint struct {
	OrgID      uuid.UUID
	DeviceName string
	Type       string
	Endpoint   string
}

// ListDeviceNames pages the distinct device names matching any of the endpoints.
func (s *Store) ListDeviceNames(ctx context.Context, orgID uuid.UUID, kind string, endpoints []string, after string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("device endpoint page limit must be positive")
	}
	if len(endpoints) == 0 {
		return nil, nil
	}
	var names []string
	result := store.DB(ctx, s.db).Model(&deviceEndpoint{}).
		Where("org_id = ? AND type = ? AND endpoint IN ? AND device_name > ?", orgID, kind, endpoints, after).
		Distinct("device_name").Order("device_name ASC").Limit(limit).Pluck("device_name", &names)
	return names, store.ErrorFromGormError(result.Error)
}

// Begin seeds known endpoints and supersedes any older attempt for this device and type.
// A nil UUID means the sampled device inputs are obsolete.
func (s *Store) Begin(ctx context.Context, orgID uuid.UUID, device *domain.Device, kind string, seeds []string) (uuid.UUID, error) {
	var attempt uuid.UUID
	err := store.RunInTransaction(ctx, s.db, func(tx *gorm.DB) error {
		current, err := lockCurrentDevice(tx, orgID, device)
		if err != nil || !current {
			return err
		}
		attempt = uuid.New()
		if err := tx.Exec(`INSERT INTO device_endpoint_discoveries (org_id, device_name, type, attempt)
			VALUES (?, ?, ?, ?) ON CONFLICT (org_id, device_name, type) DO UPDATE SET attempt = EXCLUDED.attempt`,
			orgID, *device.Metadata.Name, kind, attempt).Error; err != nil {
			return err
		}
		return addEndpoints(tx, orgID, *device.Metadata.Name, kind, seeds)
	})
	return attempt, err
}

// Record adds positively identified endpoints. A complete discovery also prunes stale entries.
func (s *Store) Record(ctx context.Context, orgID uuid.UUID, device *domain.Device, kind string, attempt uuid.UUID, endpoints []string, complete bool) error {
	return store.RunInTransaction(ctx, s.db, func(tx *gorm.DB) error {
		current, err := lockCurrentDevice(tx, orgID, device)
		if err != nil || !current {
			return err
		}
		name := *device.Metadata.Name
		var active int
		result := tx.Raw(`SELECT 1 FROM device_endpoint_discoveries WHERE org_id = ? AND device_name = ? AND type = ? AND attempt = ?`,
			orgID, name, kind, attempt).Scan(&active)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if complete {
			stale := tx.Where("org_id = ? AND device_name = ? AND type = ?", orgID, name, kind)
			if len(endpoints) > 0 {
				stale = stale.Where("endpoint NOT IN ?", endpoints)
			}
			if err := stale.Delete(&deviceEndpoint{}).Error; err != nil {
				return err
			}
		}
		return addEndpoints(tx, orgID, name, kind, endpoints)
	})
}

func lockCurrentDevice(tx *gorm.DB, orgID uuid.UUID, device *domain.Device) (bool, error) {
	// Serialize index writes with changes to the desired spec and physical device deletion.
	meta := device.Metadata
	var present int
	result := tx.Raw(`SELECT 1 FROM devices WHERE org_id = ? AND name = ? AND deleted_at IS NULL
		AND created_at = ? AND generation IS NOT DISTINCT FROM ? AND COALESCE(owner, '') = ? FOR UPDATE`,
		orgID, lo.FromPtr(meta.Name), meta.CreationTimestamp, meta.Generation, lo.FromPtr(meta.Owner)).Scan(&present)
	return result.RowsAffected != 0, result.Error
}

func addEndpoints(tx *gorm.DB, orgID uuid.UUID, deviceName, kind string, endpoints []string) error {
	if len(endpoints) == 0 {
		return nil
	}
	rows := make([]deviceEndpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		rows = append(rows, deviceEndpoint{OrgID: orgID, DeviceName: deviceName, Type: kind, Endpoint: endpoint})
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 500).Error
}
