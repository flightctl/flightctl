package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type repositoryEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newRepositoryEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *repositoryEncryptionResource {
	return &repositoryEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[domain.RepositoryKind],
	}
}

func (r *repositoryEncryptionResource) Kind() string { return domain.RepositoryKind }

func (r *repositoryEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []model.Repository
	q := r.db.WithContext(ctx).Model(&model.Repository{}).
		Where("org_id = ? AND spec IS NOT NULL", orgID).
		Order("name ASC").
		Limit(limit)
	if afterName != "" {
		q = q.Where("name > ?", afterName)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]EncryptionMigratableRow, 0, len(rows))
	for i := range rows {
		out = append(out, &repositoryMigratableRow{db: r.db, mgr: r.mgr, handler: r.handler, row: &rows[i]})
	}
	return out, nil
}

type repositoryMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.Repository
}

func (r *repositoryMigratableRow) OrgID() uuid.UUID { return r.row.OrgID }
func (r *repositoryMigratableRow) Name() string     { return r.row.Name }

func (r *repositoryMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, domain.RepositoryKind, encrypt, r.mgr, r.handler)
}

func (r *repositoryMigratableRow) Persist(ctx context.Context) error {
	expected := resourceVersionValue(r.row.ResourceVersion)
	newRV := expected + 1
	r.row.ResourceVersion = &newRV
	return persistMigratedModel(ctx, r.db, r.row, r.row.OrgID, r.row.Name, expected, []string{"Spec", "ResourceVersion", "UpdatedAt"})
}

type authProviderEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newAuthProviderEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *authProviderEncryptionResource {
	return &authProviderEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[domain.AuthProviderKind],
	}
}

func (r *authProviderEncryptionResource) Kind() string { return domain.AuthProviderKind }

func (r *authProviderEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []model.AuthProvider
	q := r.db.WithContext(ctx).Model(&model.AuthProvider{}).
		Where("org_id = ? AND spec IS NOT NULL", orgID).
		Order("name ASC").
		Limit(limit)
	if afterName != "" {
		q = q.Where("name > ?", afterName)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]EncryptionMigratableRow, 0, len(rows))
	for i := range rows {
		out = append(out, &authProviderMigratableRow{db: r.db, mgr: r.mgr, handler: r.handler, row: &rows[i]})
	}
	return out, nil
}

type authProviderMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.AuthProvider
}

func (r *authProviderMigratableRow) OrgID() uuid.UUID { return r.row.OrgID }
func (r *authProviderMigratableRow) Name() string     { return r.row.Name }

func (r *authProviderMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, domain.AuthProviderKind, encrypt, r.mgr, r.handler)
}

func (r *authProviderMigratableRow) Persist(ctx context.Context) error {
	expected := resourceVersionValue(r.row.ResourceVersion)
	newRV := expected + 1
	r.row.ResourceVersion = &newRV
	return persistMigratedModel(ctx, r.db, r.row, r.row.OrgID, r.row.Name, expected, []string{"Spec", "ResourceVersion", "UpdatedAt"})
}

type deviceEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newDeviceEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *deviceEncryptionResource {
	return &deviceEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[domain.DeviceKind],
	}
}

func (r *deviceEncryptionResource) Kind() string { return domain.DeviceKind }

func (r *deviceEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []model.Device
	q := r.db.WithContext(ctx).Model(&model.Device{}).
		Where("org_id = ? AND (rendered_config IS NOT NULL OR rendered_applications IS NOT NULL OR rendered_config_resources IS NOT NULL)", orgID).
		Order("name ASC").
		Limit(limit)
	if afterName != "" {
		q = q.Where("name > ?", afterName)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]EncryptionMigratableRow, 0, len(rows))
	for i := range rows {
		out = append(out, &deviceMigratableRow{db: r.db, mgr: r.mgr, handler: r.handler, row: &rows[i]})
	}
	return out, nil
}

type deviceMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.Device
}

func (r *deviceMigratableRow) OrgID() uuid.UUID { return r.row.OrgID }
func (r *deviceMigratableRow) Name() string     { return r.row.Name }

func (r *deviceMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, domain.DeviceKind, encrypt, r.mgr, r.handler)
}

func (r *deviceMigratableRow) Persist(ctx context.Context) error {
	expected := resourceVersionValue(r.row.ResourceVersion)
	newRV := expected + 1
	r.row.ResourceVersion = &newRV
	return persistMigratedModel(ctx, r.db, r.row, r.row.OrgID, r.row.Name, expected, []string{"RenderedConfig", "RenderedApplications", "RenderedConfigResources", "ResourceVersion", "UpdatedAt"})
}

func migrateModelRow(ctx context.Context, row any, kind string, encrypt encryption.EncryptFunc, mgr *encryption.Manager, handler encryption.ModelEncryptHandler) (bool, []string, error) {
	if handler == nil {
		return false, nil, fmt.Errorf("missing encryption handler for %s", kind)
	}

	before, err := json.Marshal(row)
	if err != nil {
		return false, nil, fmt.Errorf("marshal %s before migrate: %w", kind, err)
	}

	seen := map[string]struct{}{}
	wrappedEncrypt := func(ctx context.Context, data []byte) ([]byte, error) {
		_, keyID, encrypted, inspectErr := mgr.InspectEncrypted(data)
		if inspectErr != nil {
			return nil, fmt.Errorf("inspect %s value before migrate: %w", kind, inspectErr)
		}
		if encrypted && keyID != "" {
			seen[keyID] = struct{}{}
		}
		out, err := encrypt(ctx, data)
		if err != nil {
			return nil, err
		}
		_, keyID, encrypted, inspectErr = mgr.InspectEncrypted(out)
		if inspectErr != nil {
			return nil, fmt.Errorf("inspect %s value after migrate: %w", kind, inspectErr)
		}
		if encrypted && keyID != "" {
			seen[keyID] = struct{}{}
		}
		return out, nil
	}

	if err := handler(ctx, row, wrappedEncrypt); err != nil {
		return false, nil, err
	}

	after, err := json.Marshal(row)
	if err != nil {
		return false, nil, fmt.Errorf("marshal %s after migrate: %w", kind, err)
	}
	return !bytes.Equal(before, after), sortedKeys(seen), nil
}

func resourceVersionValue(rv *int64) int64 {
	if rv == nil {
		return 0
	}
	return *rv
}

// persistMigratedModel writes migrated fields with optimistic concurrency.
// Uses Updates(struct) so the GORM encryption plugin runs the normal production
// path; ProcessEncryption is idempotent for already-encrypted values.
func persistMigratedModel(ctx context.Context, db *gorm.DB, row any, orgID uuid.UUID, name string, expectedRV int64, columns []string) error {
	result := db.WithContext(ctx).Model(row).
		Where("org_id = ? AND name = ? AND (resource_version IS NULL OR resource_version = ?)", orgID, name, expectedRV).
		Select(columns).
		Updates(row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("%w: encryption migration concurrent update for %s/%s", flterrors.ErrResourceVersionConflict, orgID, name)
	}
	return nil
}

type enrollmentHookPolicyEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newEnrollmentHookPolicyEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *enrollmentHookPolicyEncryptionResource {
	return &enrollmentHookPolicyEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[domain.EnrollmentHookPolicyKind],
	}
}

func (r *enrollmentHookPolicyEncryptionResource) Kind() string {
	return domain.EnrollmentHookPolicyKind
}

func (r *enrollmentHookPolicyEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []model.EnrollmentHookPolicy
	q := r.db.WithContext(ctx).Model(&model.EnrollmentHookPolicy{}).
		Where("org_id = ? AND spec IS NOT NULL", orgID).
		Order("name ASC").
		Limit(limit)
	if afterName != "" {
		q = q.Where("name > ?", afterName)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]EncryptionMigratableRow, 0, len(rows))
	for i := range rows {
		out = append(out, &enrollmentHookPolicyMigratableRow{db: r.db, mgr: r.mgr, handler: r.handler, row: &rows[i]})
	}
	return out, nil
}

type enrollmentHookPolicyMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.EnrollmentHookPolicy
}

func (r *enrollmentHookPolicyMigratableRow) OrgID() uuid.UUID { return r.row.OrgID }
func (r *enrollmentHookPolicyMigratableRow) Name() string     { return r.row.Name }

func (r *enrollmentHookPolicyMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, domain.EnrollmentHookPolicyKind, encrypt, r.mgr, r.handler)
}

func (r *enrollmentHookPolicyMigratableRow) Persist(ctx context.Context) error {
	expected := resourceVersionValue(r.row.ResourceVersion)
	newRV := expected + 1
	r.row.ResourceVersion = &newRV
	return persistMigratedModel(ctx, r.db, r.row, r.row.OrgID, r.row.Name, expected, []string{"Spec", "ResourceVersion", "UpdatedAt"})
}

// enrollmentHookNotifySecretEncryptionResource is a custom encryption migration adapter
// for enrollment_hook_notify_secrets. Unlike standard resources, this table uses
// (device_name, action_index) as a composite key instead of name, and has no spec or
// resource_version column.
type enrollmentHookNotifySecretEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newEnrollmentHookNotifySecretEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *enrollmentHookNotifySecretEncryptionResource {
	return &enrollmentHookNotifySecretEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[model.EnrollmentHookNotifySecretKind],
	}
}

func (r *enrollmentHookNotifySecretEncryptionResource) Kind() string {
	return model.EnrollmentHookNotifySecretKind
}

func (r *enrollmentHookNotifySecretEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []model.EnrollmentHookNotifySecret
	q := r.db.WithContext(ctx).Model(&model.EnrollmentHookNotifySecret{}).
		Where("org_id = ?", orgID).
		Order("device_name ASC, action_index ASC").
		Limit(limit)
	if afterName != "" {
		deviceName, actionIndex, hasActionIndex, err := parseEnrollmentHookNotifySecretCursor(afterName)
		if err != nil {
			return nil, fmt.Errorf("parse enrollment hook notify secret cursor: %w", err)
		}
		if hasActionIndex {
			q = q.Where("device_name > ? OR (device_name = ? AND action_index > ?)", deviceName, deviceName, actionIndex)
		} else {
			// Resume legacy device-name-only checkpoints at the device boundary so
			// any actions that were skipped by the old cursor are migrated.
			q = q.Where("device_name >= ?", deviceName)
		}
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]EncryptionMigratableRow, 0, len(rows))
	for i := range rows {
		out = append(out, &enrollmentHookNotifySecretMigratableRow{db: r.db, mgr: r.mgr, handler: r.handler, row: &rows[i]})
	}
	return out, nil
}

type enrollmentHookNotifySecretMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.EnrollmentHookNotifySecret
}

func (r *enrollmentHookNotifySecretMigratableRow) OrgID() uuid.UUID { return r.row.OrgID }
func (r *enrollmentHookNotifySecretMigratableRow) Name() string {
	return enrollmentHookNotifySecretCursor(r.row.DeviceName, r.row.ActionIndex)
}

func enrollmentHookNotifySecretCursor(deviceName string, actionIndex int) string {
	return deviceName + ":" + strconv.Itoa(actionIndex)
}

func parseEnrollmentHookNotifySecretCursor(cursor string) (string, int, bool, error) {
	deviceName, actionIndex, hasActionIndex := strings.Cut(cursor, ":")
	if !hasActionIndex {
		return cursor, 0, false, nil
	}
	parsedActionIndex, err := strconv.Atoi(actionIndex)
	if err != nil {
		return "", 0, false, fmt.Errorf("invalid action index %q: %w", actionIndex, err)
	}
	return deviceName, parsedActionIndex, true, nil
}

func (r *enrollmentHookNotifySecretMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, model.EnrollmentHookNotifySecretKind, encrypt, r.mgr, r.handler)
}

func (r *enrollmentHookNotifySecretMigratableRow) Persist(ctx context.Context) error {
	result := r.db.WithContext(ctx).Model(r.row).
		Where("org_id = ? AND device_name = ? AND action_index = ?", r.row.OrgID, r.row.DeviceName, r.row.ActionIndex).
		Select("BearerToken").
		Updates(r.row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("%w: encryption migration concurrent update for %s/%s/%d",
			flterrors.ErrResourceVersionConflict, r.row.OrgID, r.row.DeviceName, r.row.ActionIndex)
	}
	return nil
}

type instanceIdentityEncryptionResource struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
}

func newInstanceIdentityEncryptionResource(db *gorm.DB, mgr *encryption.Manager) *instanceIdentityEncryptionResource {
	return &instanceIdentityEncryptionResource{
		db:      db,
		mgr:     mgr,
		handler: model.EncryptionHandlers()[model.InstanceIdentityKind],
	}
}

func (r *instanceIdentityEncryptionResource) Kind() string {
	return model.InstanceIdentityKind
}

func (r *instanceIdentityEncryptionResource) NextPage(ctx context.Context, orgID uuid.UUID, afterName string, limit int) ([]EncryptionMigratableRow, error) {
	if orgID != uuid.Nil || limit <= 0 {
		return nil, nil
	}
	name := strconv.Itoa(model.InstanceIdentityRowID)
	if afterName != "" && afterName >= name {
		return nil, nil
	}
	var row model.InstanceIdentity
	result := r.db.WithContext(ctx).Take(&row, "id = ?", model.InstanceIdentityRowID)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, result.Error
	}
	return []EncryptionMigratableRow{&instanceIdentityMigratableRow{
		db:      r.db,
		mgr:     r.mgr,
		handler: r.handler,
		row:     &row,
	}}, nil
}

type instanceIdentityMigratableRow struct {
	db      *gorm.DB
	mgr     *encryption.Manager
	handler encryption.ModelEncryptHandler
	row     *model.InstanceIdentity
}

func (r *instanceIdentityMigratableRow) OrgID() uuid.UUID { return uuid.Nil }
func (r *instanceIdentityMigratableRow) Name() string     { return strconv.Itoa(r.row.ID) }

func (r *instanceIdentityMigratableRow) Migrate(ctx context.Context, encrypt encryption.EncryptFunc) (bool, []string, error) {
	return migrateModelRow(ctx, r.row, model.InstanceIdentityKind, encrypt, r.mgr, r.handler)
}

func (r *instanceIdentityMigratableRow) Persist(ctx context.Context) error {
	result := r.db.WithContext(ctx).Model(r.row).
		Where("id = ?", r.row.ID).
		Select("PrivateKey", "UpdatedAt").
		Updates(r.row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return flterrors.ErrResourceNotFound
	}
	return nil
}
