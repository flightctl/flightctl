package localprojection

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store owns the local projection worker's database access. It reads local
// device keys and rows, maintains the dirty-key table, and compares device
// keys with local all_devices rows during reconciliation. Inventory writes go
// through the federated device store so all_devices keeps one writer API.
type Store struct {
	db *gorm.DB
}

// NewStore creates the local projection store.
func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

func (s *Store) getDB(ctx context.Context) *gorm.DB {
	return store.DB(ctx, s.db)
}

// WithTransaction runs fn in a transaction. Store methods join the
// transaction carried by ctx.
func (s *Store) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return store.WithTransaction(ctx, s.db, fn)
}

// ListDirty returns a deterministic batch of keys waiting to be projected.
func (s *Store) ListDirty(ctx context.Context, limit int) ([]model.FederatedDeviceDirty, error) {
	if limit <= 0 {
		limit = DefaultBatchSize
	}
	var keys []model.FederatedDeviceDirty
	result := s.getDB(ctx).
		Order("org_id ASC, fingerprint ASC").
		Limit(limit).
		Find(&keys)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return keys, nil
}

// LockDirty locks one dirty key for the caller's transaction. It returns nil
// when another worker has already removed the key.
func (s *Store) LockDirty(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDeviceDirty, error) {
	var key model.FederatedDeviceDirty
	result := s.getDB(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).
		Take(&key)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return &key, nil
}

// DeleteDirty removes a key after a successful projection.
func (s *Store) DeleteDirty(ctx context.Context, orgID uuid.UUID, fingerprint string) error {
	result := s.getDB(ctx).
		Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).
		Delete(&model.FederatedDeviceDirty{})
	if result.Error != nil {
		return store.ErrorFromGormError(result.Error)
	}
	return nil
}

// GetDevice loads the local device row. It returns nil when the device no
// longer exists.
func (s *Store) GetDevice(ctx context.Context, orgID uuid.UUID, name string) (*model.Device, error) {
	var device model.Device
	result := s.getDB(ctx).
		Where("org_id = ? AND name = ?", orgID, name).
		Take(&device)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return &device, nil
}

// GetFleet resolves a fleet from this instance's own objects. It returns nil
// when the fleet does not exist, leaving the reference unresolved.
func (s *Store) GetFleet(ctx context.Context, orgID uuid.UUID, name string) (*domain.Fleet, error) {
	var fleet model.Fleet
	result := s.getDB(ctx).
		Where("org_id = ? AND name = ?", orgID, name).
		Take(&fleet)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return fleet.ToApiResource()
}

// GetCatalogItem resolves a catalog item from this instance's own objects. It
// returns nil when the catalog or item does not exist.
func (s *Store) GetCatalogItem(ctx context.Context, orgID uuid.UUID, catalogName, itemName string) (*domain.CatalogItem, error) {
	var item model.CatalogItem
	result := s.getDB(ctx).
		Where("org_id = ? AND catalog_name = ? AND app_name = ?", orgID, catalogName, itemName).
		Take(&item)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return item.ToApiResource(), nil
}

// GetRepository resolves a repository from this instance's own objects. It
// returns nil when the repository does not exist.
func (s *Store) GetRepository(ctx context.Context, orgID uuid.UUID, name string) (*domain.Repository, error) {
	var repository model.Repository
	result := s.getDB(ctx).
		Where("org_id = ? AND name = ?", orgID, name).
		Take(&repository)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return repository.ToApiResource()
}

// ReconcileLocalKeys compares local device keys with local all_devices rows
// and records the differences as dirty keys. It reads keys only; it does not
// rebuild unchanged projections. The projection worker then resolves the
// dirty keys. It returns the number of missing and orphaned keys recorded.
func (s *Store) ReconcileLocalKeys(ctx context.Context) (missing int64, orphaned int64, err error) {
	err = store.RunInTransaction(ctx, s.db, func(tx *gorm.DB) error {
		db := tx.WithContext(ctx)

		missingResult := db.Exec(`
			INSERT INTO federated_device_dirty (org_id, fingerprint, deleted)
			SELECT d.org_id, d.name, FALSE
			FROM devices AS d
			WHERE d.deleted_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM all_devices AS ad
				WHERE ad.org_id = d.org_id
				  AND ad.fingerprint = d.name
				  AND ad.is_local = TRUE
			  )
			ON CONFLICT (org_id, fingerprint) DO UPDATE SET deleted = FALSE`)
		if missingResult.Error != nil {
			return store.ErrorFromGormError(missingResult.Error)
		}
		missing = missingResult.RowsAffected

		orphanedResult := db.Exec(`
			INSERT INTO federated_device_dirty (org_id, fingerprint, deleted)
			SELECT ad.org_id, ad.fingerprint, TRUE
			FROM all_devices AS ad
			WHERE ad.is_local = TRUE
			  AND NOT EXISTS (
				SELECT 1 FROM devices AS d
				WHERE d.org_id = ad.org_id
				  AND d.name = ad.fingerprint
				  AND d.deleted_at IS NULL
			  )
			ON CONFLICT (org_id, fingerprint) DO UPDATE SET deleted = TRUE`)
		if orphanedResult.Error != nil {
			return store.ErrorFromGormError(orphanedResult.Error)
		}
		orphaned = orphanedResult.RowsAffected
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return missing, orphaned, nil
}
