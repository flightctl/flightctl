package dependencyref

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/storeutil"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store interface {
	InitialMigration(ctx context.Context) error
	Upsert(ctx context.Context, orgID uuid.UUID, ref *model.DependencyRef) error
	ListByRefType(ctx context.Context, orgID uuid.UUID, refType string) ([]model.DependencyRef, error)
	ListByRepositoryName(ctx context.Context, orgID uuid.UUID, refType, repositoryName string) ([]model.DependencyRef, error)
	// ReplaceOCIRepositoryRefs requires the device write to be part of the same transaction.
	ReplaceOCIRepositoryRefs(ctx context.Context, orgID uuid.UUID, deviceName string, set model.OCIRepositoryAssociationSet) error
	DeleteByFleet(ctx context.Context, orgID uuid.UUID, fleetName string) error
	DeleteByDevice(ctx context.Context, orgID uuid.UUID, deviceName string) error
	ReplaceByFleet(ctx context.Context, orgID uuid.UUID, fleetName string, refs []model.DependencyRef) error
	ReplaceDeviceRefsByFleet(ctx context.Context, orgID uuid.UUID, fleetName string, refs []model.DependencyRef) error
	ReplaceByFleetDevice(ctx context.Context, orgID uuid.UUID, fleetName, deviceName string, refs []model.DependencyRef) error
	ReplaceFleetScopedDeviceRefs(ctx context.Context, orgID uuid.UUID, deviceName string, refs []model.DependencyRef) error
	ReplaceByStandaloneDevice(ctx context.Context, orgID uuid.UUID, deviceName string, refs []model.DependencyRef) error
	BulkUpsertDeviceRefs(ctx context.Context, orgID uuid.UUID, refs []model.DependencyRef) error
	ListDueGitDependencies(ctx context.Context, orgID uuid.UUID, pollInterval time.Duration) ([]model.GitDependencyProbe, error)
	ListDueHttpDependencies(ctx context.Context, orgID uuid.UUID, pollInterval time.Duration) ([]model.HttpDependencyProbe, error)
	ListSecretDependencyTargets(ctx context.Context, secretNamespace, secretName, newFingerprint string) ([]model.SecretDependencyRef, error)
}

type DependencyRefStore struct {
	dbHandler *gorm.DB
	log       logrus.FieldLogger
}

var _ Store = (*DependencyRefStore)(nil)

var configRefTypes = []string{"git", "http", "secret"}

const ociRepositoryKeyPrefix = model.DependencyRefTypeOCIRepository + ":"

func NewDependencyRefStore(db *gorm.DB, log logrus.FieldLogger) Store {
	return &DependencyRefStore{dbHandler: db, log: log}
}

func (s *DependencyRefStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *DependencyRefStore) InitialMigration(ctx context.Context) error {
	return s.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.AutoMigrate(&model.DependencyRef{}); err != nil {
			return err
		}
		return migrateOCIAssociationCleanup(tx)
	})
}

func (s *DependencyRefStore) Upsert(ctx context.Context, orgID uuid.UUID, ref *model.DependencyRef) error {
	if ref == nil {
		return fmt.Errorf("cannot upsert nil DependencyRef")
	}
	if err := validateConfigRef(*ref); err != nil {
		return err
	}
	ref.OrgID = orgID
	result := s.getDB(ctx).Save(ref)
	if result.Error != nil {
		return storeutil.ErrorFromGormError(result.Error)
	}
	return nil
}

func (s *DependencyRefStore) ListByRefType(ctx context.Context, orgID uuid.UUID, refType string) ([]model.DependencyRef, error) {
	var refs []model.DependencyRef
	result := s.getDB(ctx).Where("org_id = ? AND ref_type = ?", orgID, refType).Find(&refs)
	if result.Error != nil {
		return nil, storeutil.ErrorFromGormError(result.Error)
	}
	return refs, nil
}

func (s *DependencyRefStore) ListByRepositoryName(ctx context.Context, orgID uuid.UUID, refType, repositoryName string) ([]model.DependencyRef, error) {
	var refs []model.DependencyRef
	err := s.getDB(ctx).Where("org_id = ? AND ref_type = ? AND repository_name = ?", orgID, refType, repositoryName).Find(&refs).Error
	return refs, storeutil.ErrorFromGormError(err)
}

func (s *DependencyRefStore) DeleteByFleet(ctx context.Context, orgID uuid.UUID, fleetName string) error {
	result := s.getDB(ctx).Where("org_id = ? AND fleet_name = ? AND ref_type IN ?", orgID, fleetName, configRefTypes).Delete(&model.DependencyRef{})
	if result.Error != nil {
		return storeutil.ErrorFromGormError(result.Error)
	}
	return nil
}

// DeleteByDevice removes config dependencies for a device across fleet and standalone scopes.
func (s *DependencyRefStore) DeleteByDevice(ctx context.Context, orgID uuid.UUID, deviceName string) error {
	result := s.getDB(ctx).Where("org_id = ? AND device_name = ? AND ref_type IN ?", orgID, deviceName, configRefTypes).Delete(&model.DependencyRef{})
	if result.Error != nil {
		return storeutil.ErrorFromGormError(result.Error)
	}
	return nil
}

// ReplaceByFleet atomically replaces a fleet's template-level config dependencies.
func (s *DependencyRefStore) ReplaceByFleet(ctx context.Context, orgID uuid.UUID, fleetName string, refs []model.DependencyRef) error {
	return s.replaceConfigRefs(ctx, orgID, "fleet_name = ? AND device_name = ''", []any{fleetName}, refs)
}

// ReplaceDeviceRefsByFleet atomically replaces config dependencies for devices in a fleet.
func (s *DependencyRefStore) ReplaceDeviceRefsByFleet(ctx context.Context, orgID uuid.UUID, fleetName string, refs []model.DependencyRef) error {
	return s.replaceConfigRefs(ctx, orgID, "fleet_name = ? AND device_name <> ''", []any{fleetName}, refs)
}

// ReplaceByFleetDevice atomically replaces a device's config dependencies within one fleet.
func (s *DependencyRefStore) ReplaceByFleetDevice(ctx context.Context, orgID uuid.UUID, fleetName, deviceName string, refs []model.DependencyRef) error {
	return s.replaceConfigRefs(ctx, orgID, "fleet_name = ? AND device_name = ?", []any{fleetName, deviceName}, refs)
}

// ReplaceFleetScopedDeviceRefs atomically replaces a device's config dependencies across all fleets.
func (s *DependencyRefStore) ReplaceFleetScopedDeviceRefs(ctx context.Context, orgID uuid.UUID, deviceName string, refs []model.DependencyRef) error {
	return s.replaceConfigRefs(ctx, orgID, "device_name = ? AND fleet_name <> ''", []any{deviceName}, refs)
}

// ReplaceByStandaloneDevice atomically replaces a standalone device's config dependencies.
func (s *DependencyRefStore) ReplaceByStandaloneDevice(ctx context.Context, orgID uuid.UUID, deviceName string, refs []model.DependencyRef) error {
	return s.replaceConfigRefs(ctx, orgID, "fleet_name = '' AND device_name = ?", []any{deviceName}, refs)
}

func (s *DependencyRefStore) ReplaceOCIRepositoryRefs(ctx context.Context, orgID uuid.UUID, deviceName string, set model.OCIRepositoryAssociationSet) error {
	refs := make([]model.DependencyRef, 0, len(set.Associations))
	for _, association := range set.Associations {
		refs = append(refs, model.DependencyRef{
			ResourceKey: ociRepositoryKeyPrefix + association.RepositoryName,
			FleetName:   &set.FleetName, DeviceName: &deviceName,
			RefType: model.DependencyRefTypeOCIRepository, RepositoryName: &association.RepositoryName,
			SelectedSupplier: association.SelectedSupplier, ConfigurationContributor: association.ConfigurationContributor,
			ApplicationNames: model.StringArray(association.ApplicationNames),
		})
	}
	return s.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		if len(refs) > 0 {
			if err := lockOCIAssociationParents(tx, orgID, set.FleetName); err != nil {
				return err
			}
		}
		return replaceRefs(tx, orgID, []string{model.DependencyRefTypeOCIRepository}, "device_name = ?", []any{deviceName}, refs)
	})
}

// The device write holds its row lock. Keep the other parents live until the delete hooks can see the new rows.
func lockOCIAssociationParents(tx *gorm.DB, orgID uuid.UUID, fleetName string) error {
	lock := clause.Locking{Strength: "KEY SHARE"}
	if err := tx.Clauses(lock).Select("id").Take(&model.Organization{}, "id = ?", orgID).Error; err != nil {
		return storeutil.ErrorFromGormError(err)
	}
	if fleetName != "" {
		err := tx.Clauses(lock).Select("name").Take(&model.Fleet{}, "org_id = ? AND name = ? AND spec IS NOT NULL", orgID, fleetName).Error
		return storeutil.ErrorFromGormError(err)
	}
	return nil
}

func validateConfigRef(ref model.DependencyRef) error {
	if !slices.Contains(configRefTypes, ref.RefType) || strings.HasPrefix(ref.ResourceKey, ociRepositoryKeyPrefix) {
		return fmt.Errorf("invalid config dependency ref type or resource key: %q, %q", ref.RefType, ref.ResourceKey)
	}
	return nil
}

func (s *DependencyRefStore) replaceConfigRefs(ctx context.Context, orgID uuid.UUID, where string, args []any, refs []model.DependencyRef) error {
	for _, ref := range refs {
		if err := validateConfigRef(ref); err != nil {
			return err
		}
	}
	return s.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		return replaceRefs(tx, orgID, configRefTypes, where, args, refs)
	})
}

func replaceRefs(tx *gorm.DB, orgID uuid.UUID, refTypes []string, where string, args []any, refs []model.DependencyRef) error {
	if err := tx.Where("org_id = ? AND ref_type IN ?", orgID, refTypes).Where(where, args...).Delete(&model.DependencyRef{}).Error; err != nil {
		return storeutil.ErrorFromGormError(err)
	}
	if len(refs) == 0 {
		return nil
	}
	for i := range refs {
		refs[i].OrgID = orgID
	}
	return storeutil.ErrorFromGormError(tx.Create(&refs).Error)
}

// BulkUpsertDeviceRefs inserts device-level dependency refs, updating the
// revision and resource_key on conflict. Used by fleet rollout to populate
// refs for parameterized git revisions after template resolution.
func (s *DependencyRefStore) BulkUpsertDeviceRefs(ctx context.Context, orgID uuid.UUID, refs []model.DependencyRef) error {
	if len(refs) == 0 {
		return nil
	}
	for i := range refs {
		refs[i].OrgID = orgID
	}
	for _, ref := range refs {
		if err := validateConfigRef(ref); err != nil {
			return err
		}
	}
	return s.getDB(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "org_id"}, {Name: "resource_key"}, {Name: "fleet_name"}, {Name: "device_name"}},
		DoUpdates: clause.AssignmentColumns([]string{"revision", "ref_type", "repository_name", "config_provider_name", "config_provider_names"}),
	}).Create(&refs).Error
}

// ListDueGitDependencies returns git dependency probes that are due for
// polling. It LEFT JOINs dependency_refs with sync_states so that refs
// without a sync state row (never polled) are included, filters out
// parameterized revisions, applies the poll-interval time gate, and groups
// by (repository_name, revision) with array_agg for fan-out targets. Rendered
// fingerprints are read from device service conditions so the first probe can
// detect a remote change that happened after the device rendered its dependency.
func (s *DependencyRefStore) ListDueGitDependencies(ctx context.Context, orgID uuid.UUID, pollInterval time.Duration) ([]model.GitDependencyProbe, error) {
	var probes []model.GitDependencyProbe
	err := s.getDB(ctx).
		Table("dependency_refs dr").
		Select(
			"dr.repository_name, dr.revision, ss.fingerprint, r.spec AS repo_spec, "+
				"array_agg(DISTINCT dr.fleet_name) FILTER (WHERE dr.fleet_name <> '' AND dr.device_name = '') AS fleet_names, "+
				"array_agg(DISTINCT dr.device_name) FILTER (WHERE dr.device_name <> '') AS device_names, "+
				"COALESCE(jsonb_agg(DISTINCT jsonb_build_object("+
				"'fleetName', dr.fleet_name, "+
				"'deviceName', rendered_ref.device_name, "+
				"'fingerprint', rendered_ref.fingerprint, "+
				"'deviceLevel', dr.device_name <> ''"+
				")) FILTER (WHERE rendered_ref.fingerprint IS NOT NULL AND rendered_ref.fingerprint <> ''), '[]'::jsonb) AS rendered_targets",
		).
		Joins("LEFT JOIN sync_states ss ON ss.org_id = dr.org_id AND ss.resource_key = dr.resource_key").
		Joins("LEFT JOIN repositories r ON r.org_id = dr.org_id AND r.name = dr.repository_name").
		Joins("LEFT JOIN ("+
			"SELECT first_seen_device.org_id, first_seen_device.device_name, first_seen_device.owner, "+
			"rendered_ref->>'configProviderName' AS config_provider_name, "+
			"rendered_ref->>'fingerprint' AS fingerprint "+
			"FROM ("+
			"SELECT DISTINCT d.org_id, d.name AS device_name, d.owner "+
			"FROM dependency_refs dr0 "+
			"LEFT JOIN sync_states ss0 ON ss0.org_id = dr0.org_id AND ss0.resource_key = dr0.resource_key "+
			"JOIN devices d ON d.org_id = dr0.org_id AND d.deleted_at IS NULL AND ((dr0.device_name <> '' AND d.name = dr0.device_name) OR (dr0.device_name = '' AND dr0.fleet_name <> '' AND d.owner = CONCAT('Fleet/', dr0.fleet_name))) "+
			"WHERE dr0.org_id = ? AND dr0.ref_type = 'git' AND dr0.revision NOT LIKE ? AND (ss0.fingerprint IS NULL OR ss0.fingerprint = '') AND (ss0.last_checked_at IS NULL OR ss0.last_checked_at + ? * INTERVAL '1 second' < NOW())"+
			") AS first_seen_device "+
			"JOIN devices d ON d.org_id = first_seen_device.org_id AND d.name = first_seen_device.device_name AND d.deleted_at IS NULL "+
			"CROSS JOIN LATERAL jsonb_array_elements(COALESCE(d.service_conditions->'dependencySync'->'configRefs', '[]'::jsonb)) AS rendered_ref"+
			") AS rendered_ref ON (ss.fingerprint IS NULL OR ss.fingerprint = '') AND rendered_ref.org_id = dr.org_id AND ((dr.device_name <> '' AND rendered_ref.device_name = dr.device_name) OR (dr.device_name = '' AND dr.fleet_name <> '' AND rendered_ref.owner = CONCAT('Fleet/', dr.fleet_name))) AND (rendered_ref.config_provider_name = dr.config_provider_name OR rendered_ref.config_provider_name = ANY(COALESCE(dr.config_provider_names, ARRAY[]::text[])))", orgID, "%{{%", pollInterval.Seconds()).
		Where("dr.org_id = ?", orgID).
		Where("dr.ref_type = 'git'").
		Where("dr.revision NOT LIKE ?", "%{{%").
		Where("ss.last_checked_at IS NULL OR ss.last_checked_at + ? * INTERVAL '1 second' < NOW()", pollInterval.Seconds()).
		Group("dr.repository_name, dr.revision, ss.fingerprint, r.spec").
		Scan(&probes).Error
	if err != nil {
		return nil, storeutil.ErrorFromGormError(err)
	}
	return probes, nil
}

// ListDueHttpDependencies returns HTTP dependency probes that are due for
// polling. Mirrors ListDueGitDependencies but filters by ref_type='http' and
// groups by (repository_name, http_suffix).
func (s *DependencyRefStore) ListDueHttpDependencies(ctx context.Context, orgID uuid.UUID, pollInterval time.Duration) ([]model.HttpDependencyProbe, error) {
	var probes []model.HttpDependencyProbe
	err := s.getDB(ctx).
		Table("dependency_refs dr").
		Select(
			"dr.repository_name, dr.http_suffix, ss.fingerprint, r.spec AS repo_spec, "+
				"array_agg(DISTINCT dr.fleet_name) FILTER (WHERE dr.fleet_name <> '' AND dr.device_name = '') AS fleet_names, "+
				"array_agg(DISTINCT dr.device_name) FILTER (WHERE dr.device_name <> '') AS device_names",
		).
		Joins("LEFT JOIN sync_states ss ON ss.org_id = dr.org_id AND ss.resource_key = dr.resource_key").
		Joins("LEFT JOIN repositories r ON r.org_id = dr.org_id AND r.name = dr.repository_name").
		Where("dr.org_id = ?", orgID).
		Where("dr.ref_type = 'http'").
		Where("ss.last_checked_at IS NULL OR ss.last_checked_at + ? * INTERVAL '1 second' < NOW()", pollInterval.Seconds()).
		Group("dr.repository_name, dr.http_suffix, ss.fingerprint, r.spec").
		Scan(&probes).Error
	if err != nil {
		return nil, storeutil.ErrorFromGormError(err)
	}
	return probes, nil
}

// ListSecretDependencyTargets returns flat rows of (orgID, fleetName, deviceName)
// for all dependency_refs matching the given secret where the stored fingerprint
// differs from newFingerprint (or no fingerprint exists yet).
func (s *DependencyRefStore) ListSecretDependencyTargets(ctx context.Context, secretNamespace, secretName, newFingerprint string) ([]model.SecretDependencyRef, error) {
	var refs []model.SecretDependencyRef
	err := s.getDB(ctx).
		Table("dependency_refs dr").
		Select("dr.org_id, dr.fleet_name, dr.device_name, ss.fingerprint").
		Joins("LEFT JOIN sync_states ss ON ss.resource_key = dr.resource_key").
		Where("dr.ref_type = 'secret'").
		Where("dr.secret_namespace = ?", secretNamespace).
		Where("dr.secret_name = ?", secretName).
		Where("ss.fingerprint IS NULL OR ss.fingerprint != ?", newFingerprint).
		Scan(&refs).Error
	if err != nil {
		return nil, storeutil.ErrorFromGormError(err)
	}
	return refs, nil
}
