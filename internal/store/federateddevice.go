package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// SortByInstance sorts by the instance that owns the device.
	SortByInstance SortColumn = "source_instance"
	// SortByLastReceivedAt sorts by the time the parent last received the
	// device from its source.
	SortByLastReceivedAt SortColumn = "last_received_at"
	// SortByFingerprint sorts by the cross-instance device identity.
	SortByFingerprint SortColumn = "fingerprint"

	// SortBySourceInstance is an explicit alias for SortByInstance.
	SortBySourceInstance = SortByInstance
	// SortByLastReceived is a convenience alias for SortByLastReceivedAt.
	SortByLastReceived = SortByLastReceivedAt
)

// FederatedDeviceListParams extends ListParams with the instance filter of
// the federated inventory. Organization scoping is always supplied
// separately, as it is for the other stores.
type FederatedDeviceListParams struct {
	ListParams
	// Instance filters by the owning source instance.
	Instance *string
	// SourceInstance is an alias for Instance.
	SourceInstance *string
}

// FederatedDeviceListMetadata mirrors the list metadata exposed by the
// other resource stores.
type FederatedDeviceListMetadata struct {
	Continue           *string
	RemainingItemCount *int64
}

// FederatedDeviceList is one page of the federated inventory.
type FederatedDeviceList struct {
	Items    []model.FederatedDevice
	Metadata FederatedDeviceListMetadata

	// Continue and RemainingItemCount are kept as direct aliases of the
	// metadata fields for callers that use the flat form.
	Continue           *string
	RemainingItemCount *int64
}

// FederatedDeviceListResult is an alias kept for callers that prefer the
// explicit result name.
type FederatedDeviceListResult = FederatedDeviceList

// FederatedDeviceStore is the read/write store for the all_devices inventory.
// Its data methods never read or write local device rows; the migration only
// installs the dirty-key trigger on the devices table.
type FederatedDeviceStore struct {
	dbHandler *gorm.DB
}

// FederatedDeviceStoreAPI is the interface exposed to callers.
type FederatedDeviceStoreAPI interface {
	InitialMigration(ctx context.Context) error
	Get(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error)
	Find(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error)
	List(ctx context.Context, orgID uuid.UUID, listParams FederatedDeviceListParams) (*FederatedDeviceList, error)
	ListByInstance(ctx context.Context, orgID uuid.UUID, instance string, listParams ListParams) (*FederatedDeviceList, error)
	ListByName(ctx context.Context, orgID uuid.UUID, name string) ([]model.FederatedDevice, error)
	Count(ctx context.Context, orgID uuid.UUID, listParams FederatedDeviceListParams) (int64, error)
	Upsert(ctx context.Context, device *model.FederatedDevice) error
	Delete(ctx context.Context, orgID uuid.UUID, fingerprint string) (bool, error)
	DeleteByInstance(ctx context.Context, orgID uuid.UUID, instance string) (int64, error)
	ListOrganizationsBySourceInstance(ctx context.Context, instance string) ([]uuid.UUID, error)
	DeleteByInstanceBatch(ctx context.Context, orgID uuid.UUID, instance string, limit int) (int64, error)
	DeleteBySourceBatch(ctx context.Context, orgID uuid.UUID, instance, sourceOrg string, limit int) (int64, error)
}

var _ FederatedDeviceStoreAPI = (*FederatedDeviceStore)(nil)

// NewFederatedDeviceStore creates the all_devices store.
func NewFederatedDeviceStore(db *gorm.DB, _ logrus.FieldLogger) *FederatedDeviceStore {
	return &FederatedDeviceStore{dbHandler: db}
}

// NewAllDeviceStore is an alias for NewFederatedDeviceStore.
func NewAllDeviceStore(db *gorm.DB, log logrus.FieldLogger) *FederatedDeviceStore {
	return NewFederatedDeviceStore(db, log)
}

func (s *FederatedDeviceStore) getDB(ctx context.Context) *gorm.DB {
	return DB(ctx, s.dbHandler)
}

// InitialMigration creates the three federated-inventory tables, their
// indexes, and the triggers that feed local projection and child reporting.
// It does not alter any existing table, so the previous version can keep
// running while the migration is applied.
func (s *FederatedDeviceStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)
	if err := db.AutoMigrate(
		&model.FederatedDevice{},
		&model.DeviceReportState{},
		&model.FederatedDeviceDirty{},
	); err != nil {
		return err
	}

	if db.Dialector.Name() != "postgres" {
		return nil
	}
	if !db.Migrator().HasIndex(&model.FederatedDevice{}, "idx_all_devices_labels") {
		if err := db.Exec("CREATE INDEX idx_all_devices_labels ON all_devices USING GIN (labels)").Error; err != nil {
			return err
		}
	}
	if err := s.createLocalDeviceDirtyTrigger(db); err != nil {
		return err
	}
	return s.createDeviceReportStateTrigger(db)
}

// createDeviceReportStateTrigger advances the per-device report token in the
// same transaction as every all_devices change. It covers local devices
// written by the projection worker and devices learned from downstream
// instances written by the instance service. A delete keeps a tombstone row
// until the parent acknowledges it.
func (s *FederatedDeviceStore) createDeviceReportStateTrigger(db *gorm.DB) error {
	if !db.Migrator().HasTable(&model.DeviceReportState{}) {
		return nil
	}
	// Creating a trigger requires ownership of the table. The production
	// migration runs as the owner; application-user callers leave trigger
	// management to that migration.
	var canManageTrigger bool
	if err := db.Raw(`
		SELECT pg_catalog.pg_has_role(current_user, c.relowner, 'USAGE')
		FROM pg_catalog.pg_class AS c
		WHERE c.oid = 'all_devices'::regclass`).Scan(&canManageTrigger).Error; err != nil {
		return err
	}
	if !canManageTrigger {
		return nil
	}

	triggerSQL := `
	DROP TRIGGER IF EXISTS device_report_state_change ON all_devices;
	DROP FUNCTION IF EXISTS advance_device_report_state();

	CREATE OR REPLACE FUNCTION advance_device_report_state()
	RETURNS TRIGGER AS $$
	DECLARE
		target_org uuid;
		target_fingerprint text;
		target_deleted boolean;
	BEGIN
		IF TG_OP = 'DELETE' THEN
			target_org := OLD.org_id;
			target_fingerprint := OLD.fingerprint;
			target_deleted := TRUE;
		ELSE
			IF TG_OP = 'UPDATE' AND (OLD.org_id <> NEW.org_id OR OLD.fingerprint <> NEW.fingerprint) THEN
				INSERT INTO device_report_state (org_id, fingerprint, current_token, acked_token, deleted)
				VALUES (OLD.org_id, OLD.fingerprint, 1, NULL, TRUE)
				ON CONFLICT (org_id, fingerprint) DO UPDATE SET
					current_token = device_report_state.current_token + 1,
					deleted = TRUE;
			END IF;
			target_org := NEW.org_id;
			target_fingerprint := NEW.fingerprint;
			target_deleted := FALSE;
		END IF;

		INSERT INTO device_report_state (org_id, fingerprint, current_token, acked_token, deleted)
		VALUES (target_org, target_fingerprint, 1, NULL, target_deleted)
		ON CONFLICT (org_id, fingerprint) DO UPDATE SET
			current_token = device_report_state.current_token + 1,
			deleted = EXCLUDED.deleted;

		IF TG_OP = 'DELETE' THEN
			RETURN OLD;
		END IF;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql;

	CREATE TRIGGER device_report_state_change
	AFTER INSERT OR UPDATE OR DELETE ON all_devices
	FOR EACH ROW
	EXECUTE FUNCTION advance_device_report_state();
	`
	return db.Exec(triggerSQL).Error
}

// createLocalDeviceDirtyTrigger records local device keys in
// federated_device_dirty. The trigger only writes the key; the projection
// worker loads the device and builds the flattened projection asynchronously.
// A delete marks the key so the worker removes the projection. Re-creating a
// device with the same key clears the delete marker.
func (s *FederatedDeviceStore) createLocalDeviceDirtyTrigger(db *gorm.DB) error {
	// The device store is migrated before the federated inventory. The guard
	// keeps the additive migration usable on its own in tests and tooling.
	if !db.Migrator().HasTable(&model.Device{}) {
		return nil
	}
	// Creating a trigger requires ownership of the table. The production
	// migration runs as the owner; application-user callers (for example
	// tests) leave trigger management to that migration.
	var canManageTrigger bool
	if err := db.Raw(`
		SELECT pg_catalog.pg_has_role(current_user, c.relowner, 'USAGE')
		FROM pg_catalog.pg_class AS c
		WHERE c.oid = 'devices'::regclass`).Scan(&canManageTrigger).Error; err != nil {
		return err
	}
	if !canManageTrigger {
		return nil
	}

	triggerSQL := `
	DROP TRIGGER IF EXISTS federated_device_dirty_change ON devices;
	DROP FUNCTION IF EXISTS mark_federated_device_dirty();

	CREATE OR REPLACE FUNCTION mark_federated_device_dirty()
	RETURNS TRIGGER AS $$
	BEGIN
		IF TG_OP = 'DELETE' THEN
			INSERT INTO federated_device_dirty (org_id, fingerprint, deleted)
			VALUES (OLD.org_id, OLD.name, TRUE)
			ON CONFLICT (org_id, fingerprint) DO UPDATE SET deleted = TRUE;
			RETURN OLD;
		END IF;

		IF TG_OP = 'UPDATE' AND (OLD.org_id <> NEW.org_id OR OLD.name <> NEW.name) THEN
			INSERT INTO federated_device_dirty (org_id, fingerprint, deleted)
			VALUES (OLD.org_id, OLD.name, TRUE)
			ON CONFLICT (org_id, fingerprint) DO UPDATE SET deleted = TRUE;
		END IF;

		INSERT INTO federated_device_dirty (org_id, fingerprint, deleted)
		VALUES (NEW.org_id, NEW.name, FALSE)
		ON CONFLICT (org_id, fingerprint) DO UPDATE SET deleted = FALSE;
		RETURN NEW;
	END;
	$$ LANGUAGE plpgsql;

	CREATE TRIGGER federated_device_dirty_change
	AFTER INSERT OR UPDATE OR DELETE ON devices
	FOR EACH ROW
	EXECUTE FUNCTION mark_federated_device_dirty();
	`
	return db.Exec(triggerSQL).Error
}

// Get returns the device with the given fingerprint in the organization.
func (s *FederatedDeviceStore) Get(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error) {
	device, err := s.Find(ctx, orgID, fingerprint)
	if err != nil {
		return nil, err
	}
	if device == nil {
		return nil, ErrorFromGormError(gorm.ErrRecordNotFound)
	}
	return device, nil
}

// Find returns the device with the given fingerprint, or nil when it does
// not exist.
func (s *FederatedDeviceStore) Find(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error) {
	var device model.FederatedDevice
	result := s.getDB(ctx).Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).Take(&device)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, ErrorFromGormError(result.Error)
	}
	return &device, nil
}

// List returns devices of one organization with instance, label, field,
// sorting, and pagination support. The organization is always part of the
// query, so no request can span organizations.
func (s *FederatedDeviceStore) List(ctx context.Context, orgID uuid.UUID, listParams FederatedDeviceListParams) (*FederatedDeviceList, error) {
	query, sortColumns, err := s.buildFilteredQuery(ctx, orgID, listParams)
	if err != nil {
		return nil, err
	}
	query = applyFederatedDeviceSort(query, sortColumns, listParams.SortOrder)

	limit := listParams.Limit
	if limit < 0 {
		return nil, fmt.Errorf("limit must not be negative")
	}

	effective := listParams.ListParams
	effective.SortColumns = sortColumns
	if limit > 0 {
		if listParams.Continue != nil && len(listParams.Continue.Names) != len(sortColumns) {
			return nil, fmt.Errorf("continue token has %d sort values, expected %d", len(listParams.Continue.Names), len(sortColumns))
		}
		query = AddPaginationToQuery(query, limit+1, listParams.Continue, effective)
	}

	var devices []model.FederatedDevice
	if err := query.Find(&devices).Error; err != nil {
		return nil, ErrorFromGormError(err)
	}

	result := &FederatedDeviceList{Items: devices}
	if limit == 0 || len(devices) <= limit {
		return result, nil
	}

	// The extra row is the first row of the next page. Using it for the
	// continue token keeps the remaining count exact.
	next := devices[limit]
	devices = devices[:limit]
	result.Items = devices

	continueValues := make([]string, len(sortColumns))
	for i, column := range sortColumns {
		value, err := federatedDeviceSortValue(next, column)
		if err != nil {
			return nil, err
		}
		continueValues[i] = value
	}

	var remaining int64
	if listParams.Continue != nil {
		remaining = listParams.Continue.Count - int64(limit)
		if remaining < 1 {
			remaining = 1
		}
	} else {
		countQuery, _, err := s.buildFilteredQuery(ctx, orgID, listParams)
		if err != nil {
			return nil, err
		}
		remaining = CountRemainingItems(countQuery, continueValues, effective)
	}

	result.Continue = BuildContinueString(continueValues, remaining)
	result.RemainingItemCount = &remaining
	result.Metadata.Continue = result.Continue
	result.Metadata.RemainingItemCount = result.RemainingItemCount
	return result, nil
}

// ListByInstance is a convenience wrapper for an instance-filtered list.
func (s *FederatedDeviceStore) ListByInstance(ctx context.Context, orgID uuid.UUID, instance string, listParams ListParams) (*FederatedDeviceList, error) {
	return s.List(ctx, orgID, FederatedDeviceListParams{ListParams: listParams, Instance: &instance})
}

// ListByName returns every device with the given name in the organization.
// Names are not unique across instances, so this is deliberately a list.
func (s *FederatedDeviceStore) ListByName(ctx context.Context, orgID uuid.UUID, name string) ([]model.FederatedDevice, error) {
	var devices []model.FederatedDevice
	result := s.getDB(ctx).
		Where("org_id = ? AND name = ?", orgID, name).
		Order("fingerprint ASC").
		Find(&devices)
	if result.Error != nil {
		return nil, ErrorFromGormError(result.Error)
	}
	return devices, nil
}

// Count returns the number of devices that match the filters in one
// organization.
func (s *FederatedDeviceStore) Count(ctx context.Context, orgID uuid.UUID, listParams FederatedDeviceListParams) (int64, error) {
	query, _, err := s.buildFilteredQuery(ctx, orgID, listParams)
	if err != nil {
		return 0, err
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return 0, ErrorFromGormError(err)
	}
	return count, nil
}

// Upsert inserts or updates one flattened device projection. The primary key
// is (org_id, fingerprint), so a device reported by several instances has one
// row per organization.
func (s *FederatedDeviceStore) Upsert(ctx context.Context, device *model.FederatedDevice) error {
	if err := device.Validate(); err != nil {
		return err
	}
	if device.CreatedAt.IsZero() {
		device.CreatedAt = time.Now().UTC()
	}
	device.UpdatedAt = time.Now().UTC()

	result := s.getDB(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "org_id"}, {Name: "fingerprint"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"name",
			"source_instance",
			"source_org",
			"is_local",
			"labels",
			"status",
			"fleet_ref",
			"catalog_refs",
			"repository_refs",
			"last_received_at",
			"updated_at",
		}),
	}).Create(device)
	if result.Error != nil {
		return ErrorFromGormError(result.Error)
	}
	return nil
}

// Delete removes one device projection. It returns whether a row was
// deleted.
func (s *FederatedDeviceStore) Delete(ctx context.Context, orgID uuid.UUID, fingerprint string) (bool, error) {
	result := s.getDB(ctx).Where("org_id = ? AND fingerprint = ?", orgID, fingerprint).Delete(&model.FederatedDevice{})
	if result.Error != nil {
		return false, ErrorFromGormError(result.Error)
	}
	return result.RowsAffected > 0, nil
}

// DeleteByInstance removes all projections owned by an instance in one
// organization. It returns the number of deleted rows.
func (s *FederatedDeviceStore) DeleteByInstance(ctx context.Context, orgID uuid.UUID, instance string) (int64, error) {
	result := s.getDB(ctx).Where("org_id = ? AND source_instance = ?", orgID, instance).Delete(&model.FederatedDevice{})
	if result.Error != nil {
		return 0, ErrorFromGormError(result.Error)
	}
	return result.RowsAffected, nil
}

// ListOrganizationsBySourceInstance returns the parent organizations that
// hold projections owned by the given source instance. It is used when an
// instance is removed and its inventory must be deleted across every grant.
func (s *FederatedDeviceStore) ListOrganizationsBySourceInstance(ctx context.Context, instance string) ([]uuid.UUID, error) {
	if strings.TrimSpace(instance) == "" {
		return nil, nil
	}
	var orgIDs []uuid.UUID
	result := s.getDB(ctx).
		Model(&model.FederatedDevice{}).
		Where("source_instance = ?", instance).
		Distinct().
		Pluck("org_id", &orgIDs)
	if result.Error != nil {
		return nil, ErrorFromGormError(result.Error)
	}
	return orgIDs, nil
}

// DeleteByInstanceBatch removes at most limit projections owned by an
// instance in one organization. Callers repeat the call until it returns zero
// so a large inventory is removed in bounded transactions.
func (s *FederatedDeviceStore) DeleteByInstanceBatch(ctx context.Context, orgID uuid.UUID, instance string, limit int) (int64, error) {
	return s.deleteBatch(ctx, orgID, instance, "", limit)
}

// DeleteBySourceBatch removes at most limit projections owned by an instance
// for one source organization. It is used when a single organization grant is
// removed while other grants of the same child remain.
func (s *FederatedDeviceStore) DeleteBySourceBatch(ctx context.Context, orgID uuid.UUID, instance, sourceOrg string, limit int) (int64, error) {
	if strings.TrimSpace(sourceOrg) == "" {
		return 0, fmt.Errorf("source organization is required")
	}
	return s.deleteBatch(ctx, orgID, instance, sourceOrg, limit)
}

func (s *FederatedDeviceStore) deleteBatch(ctx context.Context, orgID uuid.UUID, instance, sourceOrg string, limit int) (int64, error) {
	if limit <= 0 {
		limit = 500
	}
	query := `
		DELETE FROM all_devices
		WHERE (org_id, fingerprint) IN (
			SELECT org_id, fingerprint FROM all_devices
			WHERE org_id = ? AND source_instance = ?`
	args := []any{orgID, instance}
	if sourceOrg != "" {
		query += " AND source_org = ?"
		args = append(args, sourceOrg)
	}
	query += " LIMIT ? )"
	args = append(args, limit)

	result := s.getDB(ctx).Exec(query, args...)
	if result.Error != nil {
		return 0, ErrorFromGormError(result.Error)
	}
	return result.RowsAffected, nil
}

// buildFilteredQuery builds the organization-scoped filter query, including
// the instance and label filters, and returns the effective sort columns.
// Sorting and pagination are applied by the caller.
func (s *FederatedDeviceStore) buildFilteredQuery(ctx context.Context, orgID uuid.UUID, listParams FederatedDeviceListParams) (*gorm.DB, []SortColumn, error) {
	sortColumns, err := normalizeFederatedDeviceSortColumns(listParams.SortColumns)
	if err != nil {
		return nil, nil, err
	}
	if listParams.SortOrder != nil && *listParams.SortOrder != SortAsc && *listParams.SortOrder != SortDesc {
		return nil, nil, fmt.Errorf("unsupported federated device sort order %q", *listParams.SortOrder)
	}

	query, err := ListQuery(&model.FederatedDevice{}).BuildNoOrder(ctx, s.getDB(ctx), orgID, listParams.ListParams)
	if err != nil {
		return nil, nil, err
	}

	instance := listParams.Instance
	if instance == nil {
		instance = listParams.SourceInstance
	}
	if instance != nil && strings.TrimSpace(*instance) != "" {
		query = query.Where("source_instance = ?", *instance)
	}

	return query, sortColumns, nil
}

// applyFederatedDeviceSort applies the allowlisted sort columns. The
// fingerprint tie-breaker was appended during normalization, so the order is
// deterministic even for duplicate names, instances, or timestamps.
func applyFederatedDeviceSort(query *gorm.DB, sortColumns []SortColumn, sortOrder *SortOrder) *gorm.DB {
	order := SortAsc
	if sortOrder != nil {
		order = *sortOrder
	}
	orderExprs := make([]string, 0, len(sortColumns))
	for _, column := range sortColumns {
		orderExprs = append(orderExprs, fmt.Sprintf("%s %s", column, order))
	}
	return query.Order(strings.Join(orderExprs, ", "))
}

// normalizeFederatedDeviceSortColumns maps public sort names to allowlisted
// database columns. A fingerprint tie-breaker is appended so pagination is
// stable when names, instances, or receive timestamps are equal.
func normalizeFederatedDeviceSortColumns(columns []SortColumn) ([]SortColumn, error) {
	if len(columns) == 0 {
		columns = []SortColumn{SortByName}
	}

	normalized := make([]SortColumn, 0, len(columns)+1)
	seen := make(map[SortColumn]struct{}, len(columns)+1)
	for _, column := range columns {
		var resolved SortColumn
		switch strings.ToLower(string(column)) {
		case "name", "metadata.name":
			resolved = SortByName
		case "instance", "source_instance", "metadata.instance":
			resolved = SortByInstance
		case "lastreceivedat", "last_received_at", "metadata.lastreceivedat":
			resolved = SortByLastReceivedAt
		case "fingerprint", "metadata.fingerprint":
			resolved = SortByFingerprint
		case "createdat", "created_at", "metadata.creationtimestamp":
			resolved = SortByCreatedAt
		default:
			return nil, fmt.Errorf("unsupported federated device sort column %q", column)
		}
		if _, exists := seen[resolved]; exists {
			continue
		}
		seen[resolved] = struct{}{}
		normalized = append(normalized, resolved)
	}
	if _, exists := seen[SortByFingerprint]; !exists {
		normalized = append(normalized, SortByFingerprint)
	}
	return normalized, nil
}

func federatedDeviceSortValue(device model.FederatedDevice, column SortColumn) (string, error) {
	switch column {
	case SortByName:
		return device.Name, nil
	case SortByInstance:
		return device.SourceInstance, nil
	case SortByLastReceivedAt:
		return device.LastReceivedAt.UTC().Format(time.RFC3339Nano), nil
	case SortByCreatedAt:
		return device.CreatedAt.UTC().Format(time.RFC3339Nano), nil
	case SortByFingerprint:
		return device.Fingerprint, nil
	default:
		return "", fmt.Errorf("unsupported federated device sort column %q", column)
	}
}
