package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DeviceStatusType represents the type of device status to query
type DeviceStatusType string

const (
	DeviceStatusTypeSummary     DeviceStatusType = "summary"
	DeviceStatusTypeApplication DeviceStatusType = "application"
	DeviceStatusTypeUpdate      DeviceStatusType = "update"
)

// String returns the string representation of the status type
func (d DeviceStatusType) String() string {
	return string(d)
}

// Validate ensures the status type is valid
func (d DeviceStatusType) Validate() error {
	switch d {
	case DeviceStatusTypeSummary, DeviceStatusTypeApplication, DeviceStatusTypeUpdate:
		return nil
	default:
		return fmt.Errorf("invalid device status type: %s", d)
	}
}

// DeviceListParams extends store.ListParams with device-specific filter options.
type DeviceListParams struct {
	store.ListParams
	CveID        *string // Filter devices by CVE ID (join vulnerability_findings; selectors use devices.*)
	UpdateStages []string
}

type Store interface {
	InitialMigration(ctx context.Context) error
	WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error

	// Exposed to users
	// Create inserts a device. Duplicate names return ErrDuplicateName.
	// rendered is optional storage-only column data (nil on normal creates).
	// No events; the caller fires its own callback.
	Create(ctx context.Context, orgId uuid.UUID, device *domain.Device, rendered *DeviceRendered) (*domain.Device, error)
	// Mutate loads (or uses previous once), runs apply, and persists via Create / Update.
	// If the device does not exist, m.Device is nil and apply must assign it (create);
	// otherwise apply mutates a clone. Returns created and the pre-mutation snapshot so
	// the caller can fire its own event callback; Mutate itself never calls one.
	// Create-only API callers should use Create instead. Update-only callers should call
	// m.RequireExisting() in apply.
	// Pass WithTimestamp() when apply will run UpdateServiceSideStatus (needs LastSeen).
	Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.Device, apply DeviceApplyFunc, opts ...MutateOption) (updated *domain.Device, before *domain.Device, created bool, err error)
	// UpdateStatus writes status + resource_version. Service-owned
	// service_conditions are updated only when an option requests it.
	// previous is optional (first attempt only). No events; caller uses before/updated.
	UpdateStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device, previous *domain.Device, opts ...UpdateStatusOption) (updated *domain.Device, before *domain.Device, err error)
	// ReplaceServiceOwnedStatus updates service-owned status fields without
	// replacing the device's desired state or agent-owned status.
	ReplaceServiceOwnedStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device) (updated *domain.Device, before *domain.Device, err error)
	// UpdateAnnotations merges annotations (and applies deleteKeys) via Mutate.
	// Pass WithAnnotationMerge when the annotations to write depend on what is
	// already stored.
	UpdateAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string, opts ...UpdateAnnotationsOption) error
	GetLabelSnapshot(ctx context.Context, orgId uuid.UUID, name string) (domain.DeviceLabelSnapshot, error)
	GetLabelSyncMappingIDsByKeys(ctx context.Context, orgId uuid.UUID, labelKeys []string) (map[string][]uuid.UUID, error)
	ApplyLabels(ctx context.Context, orgId uuid.UUID, name string, snapshot domain.DeviceLabelSnapshot, desired map[string]domain.DesiredDeviceLabel, condition *domain.Condition) (domain.DeviceLabelApplyResult, error)
	Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error)
	List(ctx context.Context, orgId uuid.UUID, listParams DeviceListParams) (*domain.DeviceList, error)
	Labels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (domain.LabelList, error)
	Delete(ctx context.Context, orgId uuid.UUID, name string, eventCallback store.EventCallback) (uuid.UUID, error)
	GetRendered(ctx context.Context, orgId uuid.UUID, name string, knownRenderedVersion *string, consoleGrpcEndpoint string) (*domain.Device, error)
	Healthcheck(ctx context.Context, orgId uuid.UUID, names []string) error
	ProcessAwaitingReconnectAnnotation(ctx context.Context, orgId uuid.UUID, deviceName string, deviceReportedVersion *string) (uid uuid.UUID, conflictPaused bool, err error)
	GetLastSeen(ctx context.Context, orgId uuid.UUID, name string) (*time.Time, error)

	// Used internally
	ClearDeltaPreparingIfCurrent(ctx context.Context, orgID uuid.UUID, name string, uid *uuid.UUID, generation int64) (bool, error)
	OverwriteRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string, repositoryNames ...string) error
	ReplaceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, repositoryNames ...string) (bool, error)
	GetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, error)
	RemoveConflictPausedAnnotation(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, []domain.ObjectReference, error)
	SetOutOfDate(ctx context.Context, orgId, fleetUID uuid.UUID) error
	ListConnectivityChanged(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, cutoffTime time.Time) (*domain.DeviceList, error)
	GetWithTimestamp(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error)
	// GetWithTimestampAndStash loads the device with LastSeen and its
	// service-owned application summary stash.
	GetWithTimestampAndStash(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, *domain.ApplicationSummaryStash, error)

	// Used only by rollout
	Count(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, error)
	UnmarkRolloutSelection(ctx context.Context, orgId, fleetUID uuid.UUID) error
	MarkRolloutSelection(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, limit *int) error
	CompletionCounts(ctx context.Context, orgId, fleetUID uuid.UUID, templateVersion string, updateTimeout *time.Duration) ([]domain.DeviceCompletionCount, error)
	CountByLabels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, groupBy []string) ([]map[string]any, error)
	Summary(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.DevicesSummary, error)

	// Used by fleet selector
	ListDevicesByServiceCondition(ctx context.Context, orgId uuid.UUID, conditionType string, conditionStatus string, listParams store.ListParams) (*domain.DeviceList, error)
	// FlagDevicesForRevokedEnrollmentCredential flags up to limit devices whose
	// Enrollment Request refers to the credential with this UID. The update is
	// a single statement and is idempotent; callers repeat it until it returns
	// zero rows.
	FlagDevicesForRevokedEnrollmentCredential(ctx context.Context, orgId, credentialUID uuid.UUID, limit int) (int64, error)

	// Used by catalog
	ListDevicesByOsCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error)
	ListDevicesByAppCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error)
	ListDevicesByVolumeCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error)

	// Used by tests
	SetIntegrationTestCreateOrUpdateCallback(store.IntegrationTestCallback)
	CountByOrgAndStatus(ctx context.Context, orgId *uuid.UUID, statusType DeviceStatusType, groupByFleet bool) ([]CountByOrgAndStatusResult, error)
}
type DeviceStore struct {
	dbHandler    *gorm.DB
	log          logrus.FieldLogger
	genericStore *store.GenericStore[*model.Device, model.Device, domain.Device, domain.DeviceList]
}

// DeviceRendered holds rendered_* column values and control-plane estimates
// that are not represented directly on domain.Device. When set on
// DeviceMutation, Mutate persists them and bumps render_timestamp.
type DeviceRendered struct {
	Config          string
	ConfigResources string
	Applications    string
	OsImage         string
	UpdatePolicy    *domain.DeviceUpdatePolicySpec
	// DeltaImage is the control-plane hint stored in the rendered OS spec.
	DeltaImage     *string
	DeltaEstimates *DeviceDeltaEstimates
}

// DeviceDeltaEstimates carries control-plane size estimates through a render
// mutation into the service-owned status store.
type DeviceDeltaEstimates struct {
	OSDeltaSize           *string
	ApplicationDeltaSizes map[string]*string
}

func renderedOsSpec(rendered *DeviceRendered) domain.DeviceOsSpec {
	if rendered == nil {
		return domain.DeviceOsSpec{}
	}
	return domain.DeviceOsSpec{Image: rendered.OsImage, DeltaImage: rendered.DeltaImage}
}

func applyRenderedDeltaEstimates(device *model.Device, estimates *DeviceDeltaEstimates) {
	if device == nil {
		return
	}
	serviceConditions := model.ServiceConditions{}
	if device.ServiceConditions != nil {
		serviceConditions = device.ServiceConditions.Data
	}

	storedEstimates := &model.DeviceDeltaEstimates{}
	if estimates != nil {
		if estimates.OSDeltaSize != nil {
			deltaSize := *estimates.OSDeltaSize
			storedEstimates.OS = &model.DeviceDeltaEstimate{DeltaSize: &deltaSize}
		}
		if len(estimates.ApplicationDeltaSizes) > 0 {
			storedEstimates.Applications = make(map[string]model.DeviceDeltaEstimate, len(estimates.ApplicationDeltaSizes))
			for application, deltaSize := range estimates.ApplicationDeltaSizes {
				if deltaSize == nil {
					continue
				}
				copiedDeltaSize := *deltaSize
				storedEstimates.Applications[application] = model.DeviceDeltaEstimate{DeltaSize: &copiedDeltaSize}
			}
		}
	}
	if storedEstimates.OS == nil && len(storedEstimates.Applications) == 0 {
		storedEstimates = nil
	}
	serviceConditions.DeltaEstimates = storedEstimates
	device.ServiceConditions = model.MakeJSONField(serviceConditions)
}

// DeviceMutation is the unit apply mutates. Handlers decide all field changes.
// Device is nil on the create path until apply assigns it.
type DeviceMutation struct {
	Device   *domain.Device
	Rendered *DeviceRendered
	// ServiceConditions carries the service-owned JSON blob through the
	// mutation so internal fields (e.g. the application summary stash) are not
	// dropped when the API resource is converted back to a model.
	ServiceConditions *model.ServiceConditions
	// StoredRendered reads the rendered fields from this attempt's snapshot.
	StoredRendered func() (*DeviceRendered, error)
	// PreserveGeneration keeps metadata.generation unchanged on PersistUpdate
	// even when Spec changes (e.g. decommission historically did not bump it).
	PreserveGeneration bool
	// RepositoryRefs, when set, replaces the device's repository references
	// with exactly these names in the same transaction as the device write,
	// so neither commits without the other. An empty slice removes every
	// reference; nil leaves the references unchanged.
	RepositoryRefs *[]string
	// FleetDependencyRefs is committed atomically with the owner-checked device update.
	FleetDependencyRefs *[]model.DependencyRef
}

func (m *DeviceMutation) Resource() *domain.Device { return m.Device }

func (m *DeviceMutation) SetResource(device *domain.Device) { m.Device = device }

// ApplicationSummaryStash returns a copy of the service-owned application
// summary stash carried by this mutation.
func (m *DeviceMutation) ApplicationSummaryStash() *domain.ApplicationSummaryStash {
	if m.ServiceConditions == nil {
		return &domain.ApplicationSummaryStash{}
	}
	return &domain.ApplicationSummaryStash{
		Summary: m.ServiceConditions.ApplicationSummary,
		Version: m.ServiceConditions.ApplicationSummaryVersion,
	}
}

// SetApplicationSummaryStash records the service-owned application summary
// stash on the mutation so it is persisted with the device write.
func (m *DeviceMutation) SetApplicationSummaryStash(stash *domain.ApplicationSummaryStash) {
	if m.ServiceConditions == nil {
		m.ServiceConditions = &model.ServiceConditions{}
	}
	m.ServiceConditions.ApplicationSummary = stash.Summary
	m.ServiceConditions.ApplicationSummaryVersion = stash.Version
}

// ClearApplicationSummaryStash drops the service-owned application summary
// stash from the mutation.
func (m *DeviceMutation) ClearApplicationSummaryStash() {
	if m.ServiceConditions == nil {
		return
	}
	m.ServiceConditions.ApplicationSummary = nil
	m.ServiceConditions.ApplicationSummaryVersion = nil
}

func (m *DeviceMutation) Clone() (store.ResourceMutation[domain.Device], error) {
	out := &DeviceMutation{PreserveGeneration: m.PreserveGeneration, StoredRendered: m.StoredRendered, ServiceConditions: m.ServiceConditions}
	if m.RepositoryRefs != nil {
		refs := append([]string{}, (*m.RepositoryRefs)...)
		out.RepositoryRefs = &refs
	}
	if m.FleetDependencyRefs != nil {
		refs, err := store.CloneJSON(m.FleetDependencyRefs)
		if err != nil {
			return nil, err
		}
		out.FleetDependencyRefs = refs
	}
	if m.Device != nil {
		cloned, err := store.CloneJSON(m.Device)
		if err != nil {
			return nil, err
		}
		// Status.LastSeen is tagged json:"-" and does not survive JSON clone.
		if m.Device.Status != nil && cloned.Status != nil {
			cloned.Status.LastSeen = m.Device.Status.LastSeen
		}
		out.Device = cloned
	}
	if m.Rendered != nil {
		rendered := *m.Rendered
		if m.Rendered.UpdatePolicy != nil {
			updatePolicy, err := store.CloneJSON(m.Rendered.UpdatePolicy)
			if err != nil {
				return nil, err
			}
			rendered.UpdatePolicy = updatePolicy
		}
		if m.Rendered.DeltaEstimates != nil {
			estimates := *m.Rendered.DeltaEstimates
			if estimates.ApplicationDeltaSizes != nil {
				estimates.ApplicationDeltaSizes = make(map[string]*string, len(m.Rendered.DeltaEstimates.ApplicationDeltaSizes))
				for application, deltaSize := range m.Rendered.DeltaEstimates.ApplicationDeltaSizes {
					if deltaSize == nil {
						estimates.ApplicationDeltaSizes[application] = nil
						continue
					}
					copiedDeltaSize := *deltaSize
					estimates.ApplicationDeltaSizes[application] = &copiedDeltaSize
				}
			}
			if estimates.OSDeltaSize != nil {
				copiedDeltaSize := *estimates.OSDeltaSize
				estimates.OSDeltaSize = &copiedDeltaSize
			}
			rendered.DeltaEstimates = &estimates
		}
		out.Rendered = &rendered
	}
	return out, nil
}

// RequireExisting returns ErrResourceNotFound when Device is nil (create path).
// Update-only callers should invoke this at the start of apply.
func (m *DeviceMutation) RequireExisting() error {
	if m.Device == nil {
		return flterrors.ErrResourceNotFound
	}
	return nil
}

// DeviceApplyFunc mutates m in place on every Mutate attempt.
type DeviceApplyFunc func(m *DeviceMutation) error

type mutateConfig struct {
	withTimestamp                        bool
	withStoredRendered                   bool
	allowDecommissionManagedLabelCleanup bool
	preserveOmittedManagedLabels         bool
	explicitLabelRemovalPaths            map[string]struct{}
}

// MutateOption configures DeviceStore.Mutate.
type MutateOption func(*mutateConfig)

// WithTimestamp loads the device via GetWithTimestamp (devices ⟕ device_timestamps) so
// Status.LastSeen is populated. Use when apply will call UpdateServiceSideStatus.
func WithTimestamp() MutateOption {
	return func(c *mutateConfig) {
		c.withTimestamp = true
	}
}

// WithStoredRendered supplies a lazy reader for the mutation's stored rendered snapshot.
func WithStoredRendered() MutateOption {
	return func(c *mutateConfig) {
		c.withTimestamp = true
		c.withStoredRendered = true
	}
}

// WithDecommissionManagedLabelCleanup allows decommission to remove all labels
// owned by mappings. The update still has to set lifecycle to Decommissioning
// and clear every device label.
func WithDecommissionManagedLabelCleanup() MutateOption {
	return func(c *mutateConfig) {
		c.allowDecommissionManagedLabelCleanup = true
	}
}

// WithManagedLabelMapReplacement preserves omitted mapping-owned labels during
// a whole-map device label replacement, except for explicitly removed paths.
func WithManagedLabelMapReplacement(explicitRemovalPaths []string) MutateOption {
	return func(c *mutateConfig) {
		c.preserveOmittedManagedLabels = true
		c.explicitLabelRemovalPaths = make(map[string]struct{}, len(explicitRemovalPaths))
		for _, path := range explicitRemovalPaths {
			c.explicitLabelRemovalPaths[path] = struct{}{}
		}
	}
}

// StatusMergeOf returns the merge that opts configure for UpdateStatus, or
// nil (for tests/fakes).
func StatusMergeOf(opts ...UpdateStatusOption) StatusMergeFunc {
	cfg := &updateStatusConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg.merge
}

// StatusAndStashMergeOf returns the status+stash merge that opts configure for
// UpdateStatus, or nil (for tests/fakes).
func StatusAndStashMergeOf(opts ...UpdateStatusOption) StatusAndStashMergeFunc {
	cfg := &updateStatusConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg.statusAndStash
}

// AnnotationMergeOf returns the merge that opts configure for
// UpdateAnnotations, or nil (for tests/fakes).
func AnnotationMergeOf(opts ...UpdateAnnotationsOption) AnnotationMergeFunc {
	cfg := &updateAnnotationsConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg.merge
}

// ServiceConditionsOf returns the service-condition merge that opts configure
// for UpdateStatus, or nil (for tests/fakes).
func ServiceConditionsOf(opts ...UpdateStatusOption) ServiceConditionsMergeFunc {
	cfg := &updateStatusConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg.serviceConditions
}

// HasWithTimestamp reports whether opts include WithTimestamp (for tests/fakes).
func HasWithTimestamp(opts ...MutateOption) bool {
	cfg := &mutateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return cfg.withTimestamp
}

var _ store.ResourceMutation[domain.Device] = (*DeviceMutation)(nil)

// Make sure we conform to the Store interface
var _ Store = (*DeviceStore)(nil)

func NewDeviceStore(db *gorm.DB, log logrus.FieldLogger) *DeviceStore {
	genericStore := store.NewGenericStore[*model.Device, model.Device, domain.Device, domain.DeviceList](
		db,
		log,
		model.NewDeviceFromApiResource,
		(*model.Device).ToApiResource,
		model.DevicesToApiResource,
	)
	return &DeviceStore{dbHandler: db, log: log, genericStore: genericStore}
}

// ResumeDeltaIfCurrent clears the device's delta-preparing state only when
// its desired spec generation and its UID, if known, still match the prepare. The preparing condition is
// part of the predicate so a redelivered completion event cannot claim the
// same resource twice.
func (s *DeviceStore) ResumeDeltaIfCurrent(ctx context.Context, orgID uuid.UUID, name string, uid *uuid.UUID, generation int64) (bool, error) {
	return s.clearDeltaPreparingIfCurrent(ctx, orgID, name, uid, generation, true)
}

// ClearDeltaPreparingIfCurrent also matches an already-cleared marker, allowing
// a deadline retry to recover its resume event after a process failure.
func (s *DeviceStore) ClearDeltaPreparingIfCurrent(ctx context.Context, orgID uuid.UUID, name string, uid *uuid.UUID, generation int64) (bool, error) {
	return s.clearDeltaPreparingIfCurrent(ctx, orgID, name, uid, generation, false)
}

func (s *DeviceStore) clearDeltaPreparingIfCurrent(ctx context.Context, orgID uuid.UUID, name string, uid *uuid.UUID, generation int64, requirePreparing bool) (bool, error) {
	if generation <= 0 {
		return false, nil
	}
	result := s.getDB(ctx).Exec(`
		UPDATE devices
		SET service_conditions = (
				jsonb_set(
					COALESCE(service_conditions, '{}'::jsonb),
					'{conditions}',
					COALESCE((
						SELECT jsonb_agg(condition_json ORDER BY ordinal)
						FROM jsonb_array_elements(COALESCE(service_conditions->'conditions', '[]'::jsonb))
							WITH ORDINALITY AS condition_rows(condition_json, ordinal)
						WHERE condition_json->>'type' <> @condition_type
					), '[]'::jsonb),
					true
				)
				- 'deltaGeneration'
			),
			resource_version = resource_version + 1
		WHERE org_id = @org_id
		  AND name = @name
		  AND uid = COALESCE(CAST(@uid AS uuid), uid)
		  AND deleted_at IS NULL
		  AND generation = @generation
		  AND (NOT @require_preparing OR EXISTS (
				SELECT 1
				FROM jsonb_array_elements(COALESCE(service_conditions->'conditions', '[]'::jsonb)) AS condition_rows(condition_json)
				WHERE condition_json->>'type' = @condition_type
		  ))
	`, map[string]interface{}{
		"org_id":            orgID,
		"name":              name,
		"uid":               uid,
		"generation":        generation,
		"require_preparing": requirePreparing,
		"condition_type":    string(domain.ConditionTypeDeviceDeltaPreparing),
	})
	if result.Error != nil {
		return false, store.ErrorFromGormError(result.Error)
	}
	return result.RowsAffected > 0, nil
}

// FlagDevicesForRevokedEnrollmentCredential flags up to limit devices whose
// same-name Enrollment Request refers to the credential. Conditions are
// merged in place so unrelated service conditions survive. Already-flagged
// devices keep their original transition time and dismissed flags stay dismissed.
// Callers repeat the call until it returns zero rows.
func (s *DeviceStore) FlagDevicesForRevokedEnrollmentCredential(ctx context.Context, orgId, credentialUID uuid.UUID, limit int) (int64, error) {
	if credentialUID == uuid.Nil || limit <= 0 {
		return 0, nil
	}
	result := s.getDB(ctx).Exec(`
		WITH batch AS (
			SELECT d.uid
			FROM devices d
			WHERE d.org_id = CAST(@org_id AS uuid)
			  AND d.deleted_at IS NULL
			  AND d.name IN (
				  SELECT er.name
				  FROM enrollment_requests er
				  WHERE er.org_id = CAST(@org_id AS uuid)
				    AND er.deleted_at IS NULL
				    AND er.enrollment_certificate_uid = CAST(@credential_uid AS uuid)
			  )
			  AND d.service_conditions #>> '{enrollmentCredential,override}' IS NULL
			  AND (
				  d.service_conditions->'conditions' IS NULL
				  OR COALESCE(d.service_conditions->'enrollmentCredential'->>'revoked', 'false') <> 'true'
				  OR NOT (
					  d.service_conditions->'conditions' @> jsonb_build_array(
						  jsonb_build_object(
							  'type', CAST(@condition_type AS text),
							  'status', CAST(@condition_status AS text)
						  )
					  )
				  )
			  )
			ORDER BY d.name
			LIMIT CAST(@limit AS integer)
			FOR UPDATE
		)
		UPDATE devices d
		SET service_conditions = jsonb_set(
				COALESCE(d.service_conditions, '{}'::jsonb) || jsonb_build_object(
					'enrollmentCredential',
					COALESCE(d.service_conditions->'enrollmentCredential', '{}'::jsonb) || '{"revoked": true}'::jsonb
				),
				'{conditions}',
				COALESCE((
					SELECT jsonb_agg(condition_json ORDER BY ordinal)
					FROM jsonb_array_elements(COALESCE(NULLIF(d.service_conditions->'conditions', 'null'::jsonb), '[]'::jsonb))
						WITH ORDINALITY AS condition_rows(condition_json, ordinal)
					WHERE condition_json->>'type' <> CAST(@condition_type AS text)
				), '[]'::jsonb) || jsonb_build_array(jsonb_build_object(
					'type', CAST(@condition_type AS text),
					'status', CAST(@condition_status AS text),
					'reason', CAST(@condition_reason AS text),
					'message', CAST(@condition_message AS text),
					'lastTransitionTime', to_jsonb(now())
				)),
				true
			),
			resource_version = d.resource_version + 1
		FROM batch
		WHERE d.org_id = CAST(@org_id AS uuid)
		  AND d.uid = batch.uid
	`, map[string]interface{}{
		"org_id":            orgId,
		"credential_uid":    credentialUID,
		"condition_type":    string(domain.ConditionTypeDeviceEnrollmentCredentialRevoked),
		"condition_status":  string(domain.ConditionStatusTrue),
		"condition_reason":  domain.EnrollmentCredentialRevokedReason,
		"condition_message": domain.EnrollmentCredentialRevokedMessage,
		"limit":             limit,
	})
	if result.Error != nil {
		return 0, store.ErrorFromGormError(result.Error)
	}
	return result.RowsAffected, nil
}

func (s *DeviceStore) callEventCallback(ctx context.Context, eventCallback store.EventCallback, orgId uuid.UUID, name string, oldDevice, newDevice *domain.Device, created bool, err error) {
	if eventCallback == nil {
		return
	}

	store.SafeEventCallback(s.log, func() {
		eventCallback(ctx, domain.DeviceKind, orgId, name, oldDevice, newDevice, created, err)
	})
}

func (s *DeviceStore) getDB(ctx context.Context) *gorm.DB {
	return store.DB(ctx, s.dbHandler)
}

func (s *DeviceStore) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return store.WithTransaction(ctx, s.dbHandler, fn)
}

// inMutationTransaction runs one mutation attempt in its own transaction, or
// in the transaction ctx already carries, so that a failed attempt rolls back
// every write it made.
func (s *DeviceStore) inMutationTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if store.InTransaction(ctx) {
		return fn(ctx)
	}
	return s.WithTransaction(ctx, fn)
}

func (s *DeviceStore) SetIntegrationTestCreateOrUpdateCallback(c store.IntegrationTestCallback) {
	s.genericStore.IntegrationTestCreateOrUpdateCallback = c
}

func (s *DeviceStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)

	// AutoMigrate would rewrite the locked table to fill the new column.
	if db.Migrator().HasTable("devices") {
		if err := schema.AddIdentityColumn(db, "devices"); err != nil {
			return err
		}
	}
	if err := db.AutoMigrate(&model.Device{}, &model.DeviceLabel{}, &model.DeviceTimestamp{}, &model.DeviceRepository{}); err != nil {
		return err
	}

	if err := s.createDeviceNameIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceAliasIndexes(db); err != nil {
		return err
	}

	if err := s.createDeviceLabelsIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceAnnotationsIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceStatusIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceLabelsPartialIndex(db); err != nil {
		return err
	}

	if err := s.createServiceConditionsIndex(db); err != nil {
		return err
	}

	if err := EnsureLabelsTrigger(db); err != nil {
		return err
	}

	if err := s.createDeviceTimestampInsertTrigger(db); err != nil {
		return err
	}

	if err := s.backfillDeviceTimestamps(db); err != nil {
		return err
	}

	if err := s.dropLastSeenColumnIfExists(db); err != nil {
		return err
	}

	if err := s.createDeviceOsImageDigestIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceOsCatalogRefIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceAppCatalogRefIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceVolumeCatalogRefIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceSystemInfoOsModeIndex(db); err != nil {
		return err
	}

	if err := s.createDeviceEnrollmentCredentialIndexes(db); err != nil {
		return err
	}

	return nil
}

func (s *DeviceStore) createDeviceNameIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "idx_device_primary_key_name") {
		if db.Dialector.Name() == "postgres" {
			return db.Exec("CREATE INDEX idx_device_primary_key_name ON devices USING BTREE (name)").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "PrimaryKeyColumnName")
		}
	}
	return nil
}

func (s *DeviceStore) createDeviceAliasIndexes(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "device_alias") {
		if db.Dialector.Name() == "postgres" {
			// Enable pg_trgm extension if not already enabled
			if err := db.Exec("CREATE EXTENSION IF NOT EXISTS pg_trgm").Error; err != nil {
				return err
			}
			// Create a B-Tree index for exact matches on the 'Alias' field
			if err := db.Exec("CREATE INDEX IF NOT EXISTS device_alias_btree ON devices USING BTREE (alias)").Error; err != nil {
				return err
			}
			// Create a GIN index for substring matches on the 'Alias' field
			return db.Exec("CREATE INDEX IF NOT EXISTS device_alias_gin ON devices USING GIN (alias gin_trgm_ops)").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "device_alias")
		}
	}
	return nil
}

func (s *DeviceStore) createDeviceLabelsIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "idx_device_labels") {
		if db.Dialector.Name() == "postgres" {
			return db.Exec("CREATE INDEX idx_device_labels ON devices USING GIN (labels)").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "Labels")
		}
	}
	return nil
}

func (s *DeviceStore) createDeviceAnnotationsIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "idx_device_annotations") {
		if db.Dialector.Name() == "postgres" {
			return db.Exec("CREATE INDEX idx_device_annotations ON devices USING GIN (annotations)").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "Annotations")
		}
	}
	return nil
}

func (s *DeviceStore) createDeviceStatusIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "idx_device_status") {
		if db.Dialector.Name() == "postgres" {
			return db.Exec("CREATE INDEX idx_device_status ON devices USING GIN (status)").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "Status")
		}
	}
	return nil
}

func (s *DeviceStore) createDeviceLabelsPartialIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.DeviceLabel{}, "idx_device_labels_partial") {
		if db.Dialector.Name() == "postgres" {
			// Enable pg_trgm extension for partial matching
			if err := db.Exec("CREATE EXTENSION IF NOT EXISTS pg_trgm").Error; err != nil {
				return err
			}
			// Create GIN index for partial match searches
			return db.Exec("CREATE INDEX IF NOT EXISTS idx_device_labels_partial ON device_labels USING GIN (label_key gin_trgm_ops, label_value gin_trgm_ops)").Error
		}
	}
	return nil
}

func (s *DeviceStore) createServiceConditionsIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Device{}, "idx_devices_service_conditions") {
		if db.Dialector.Name() == "postgres" {
			// Create a GIN index on the service_conditions JSONB field
			// This provides optimal performance for JSONB path operations
			return db.Exec("CREATE INDEX IF NOT EXISTS idx_devices_service_conditions ON devices USING GIN ((service_conditions->'conditions')) WHERE service_conditions IS NOT NULL").Error
		} else {
			return db.Migrator().CreateIndex(&model.Device{}, "ServiceConditions")
		}
	}
	return nil
}

// createDeviceOsImageDigestIndex creates a partial expression index on
// devices(status->'os'->>'imageDigest') so queries that look up deployed OS
// image digests (e.g. for vulnerability scanning) can use an index scan instead
// of a full sequential scan as the devices table grows.
func (s *DeviceStore) createDeviceOsImageDigestIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_devices_os_image_digest
		ON devices ((status->'os'->>'imageDigest'))
		WHERE deleted_at IS NULL
		  AND status->'os'->>'imageDigest' IS NOT NULL
		  AND status->'os'->>'imageDigest' <> ''`).Error
}

func (s *DeviceStore) createDeviceOsCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_devices_os_catalog_ref
		ON devices ((spec->'os'->'catalogItemRef'->>'catalog'), (spec->'os'->'catalogItemRef'->>'item'))
		WHERE deleted_at IS NULL`).Error
}

func (s *DeviceStore) createDeviceAppCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_devices_app_catalog_refs
		ON devices USING GIN ((jsonb_path_query_array(spec, '$.applications[*].catalogItemRef')) jsonb_path_ops)
		WHERE deleted_at IS NULL`).Error
}

func (s *DeviceStore) createDeviceVolumeCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_devices_volume_catalog_refs
		ON devices USING GIN ((jsonb_path_query_array(spec, '$.applications[*].volumes[*].image.catalogItemRef')) jsonb_path_ops)
		WHERE deleted_at IS NULL`).Error
}

// createDeviceSystemInfoOsModeIndex creates an expression index on
// devices(status->'systemInfo'->>'osMode') so that the
// "status.systemInfo.osMode" field selector can use an index scan. The GIN
// index on the whole "status" column does not index this extracted text
// expression, so without this index PostgreSQL falls back to a sequential scan
// of the devices table on large fleets.
func (s *DeviceStore) createDeviceSystemInfoOsModeIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_devices_system_info_os_mode
		ON devices ((status->'systemInfo'->>'osMode'))
		WHERE deleted_at IS NULL`).Error
}

func (s *DeviceStore) createDeviceEnrollmentCredentialIndexes(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}

	statements := []string{
		`CREATE INDEX IF NOT EXISTS idx_devices_enrollment_credential_revoked
			ON devices ((service_conditions->'enrollmentCredential'->>'revoked'))
			WHERE deleted_at IS NULL`,
	}
	for _, statement := range statements {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

// EnsureLabelsTrigger copies the labels of devices to device_labels. The
// conflict clause of the trigger must match the primary key of device_labels,
// so this must run again in the transaction that replaces the key.
func EnsureLabelsTrigger(db *gorm.DB) error {
	if db.Dialector.Name() == "postgres" {
		byUID, err := schema.HasPrimaryKey(db, "device_labels", "device_uid", "label_key")
		if err != nil {
			return err
		}
		device, key := "org_id = NEW.org_id AND device_name = NEW.name", "org_id, device_name, label_key"
		if byUID {
			device, key = "device_uid = NEW.uid", "device_uid, label_key"
		}
		triggerSQL := `
		DROP TRIGGER IF EXISTS device_labels_insert ON devices;
		DROP TRIGGER IF EXISTS device_labels_update ON devices;

		CREATE OR REPLACE FUNCTION sync_device_labels()
		RETURNS TRIGGER AS $$
		DECLARE
			label RECORD;
		BEGIN
			IF TG_OP = 'UPDATE' THEN
				DELETE FROM device_labels
				WHERE ` + device + `
				AND label_key NOT IN (SELECT jsonb_object_keys(NEW.labels));
			END IF;

			FOR label IN SELECT * FROM jsonb_each_text(NEW.labels)
			LOOP
				INSERT INTO device_labels (device_uid, org_id, device_name, label_key, label_value)
				VALUES (NEW.uid, NEW.org_id, NEW.name, label.key, label.value)
				ON CONFLICT (` + key + `) DO UPDATE
				SET label_value = EXCLUDED.label_value;
			END LOOP;

			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;

		CREATE TRIGGER device_labels_insert
		AFTER INSERT ON devices
		FOR EACH ROW
		EXECUTE FUNCTION sync_device_labels();

		CREATE TRIGGER device_labels_update
		AFTER UPDATE OF labels ON devices
		FOR EACH ROW
		WHEN (OLD.labels IS DISTINCT FROM NEW.labels)
		EXECUTE FUNCTION sync_device_labels();
		`
		return db.Exec(triggerSQL).Error
	}
	return nil
}

func (s *DeviceStore) createDeviceTimestampInsertTrigger(db *gorm.DB) error {
	if db.Dialector.Name() == "postgres" {
		triggerSQL := `
		DROP TRIGGER IF EXISTS device_after_insert ON devices;
		DROP FUNCTION IF EXISTS create_device_timestamp();
		CREATE OR REPLACE FUNCTION create_device_timestamp()
		RETURNS TRIGGER AS $$
		BEGIN
		    INSERT INTO device_timestamps (device_uid, name, org_id)
		    VALUES (NEW.uid, NEW.name, NEW.org_id);
		    RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER device_after_insert
		AFTER INSERT ON devices
		FOR EACH ROW
		EXECUTE FUNCTION create_device_timestamp();
		`
		return db.Exec(triggerSQL).Error
	}
	return nil
}

func (s *DeviceStore) backfillDeviceTimestamps(db *gorm.DB) error {
	return db.Exec(`INSERT INTO device_timestamps (device_uid, org_id, name)
		SELECT uid, org_id, name FROM devices WHERE (org_id, name) NOT IN (SELECT org_id, name FROM device_timestamps)`).Error
}

func (s *DeviceStore) dropLastSeenColumnIfExists(db *gorm.DB) error {
	if db.Migrator().HasColumn(&model.Device{}, "last_seen") {
		return db.Migrator().DropColumn(&model.Device{}, "last_seen")
	}
	return nil
}

func (s *DeviceStore) replaceMutationReferences(ctx context.Context, orgID uuid.UUID, name string, stored *domain.Device, mutation *DeviceMutation) error {
	if mutation.RepositoryRefs != nil {
		uid, err := model.UIDFromAPI(stored.Metadata.Uid)
		if err != nil {
			return err
		}
		device := &model.Device{Resource: model.Resource{UID: uid, OrgID: orgID, Name: name}}
		if err := replaceDeviceRepositoryRefs(s.getDB(ctx), device, *mutation.RepositoryRefs); err != nil {
			return err
		}
	}
	if mutation.FleetDependencyRefs != nil {
		return dependencyrefstore.NewDependencyRefStore(s.getDB(ctx), s.log).ReplaceFleetScopedDeviceRefs(ctx, orgID, name, *mutation.FleetDependencyRefs)
	}
	return nil
}

// Mutate loads the named device (or uses previous on the first attempt), runs apply,
// and persists via GenericStore.Mutate using Create / Update.
// Missing devices are created (apply must set Device); existing ones are updated.
// The caller is responsible for firing any event callback using the returned
// before/updated/created values.
// WithTimestamp() makes loads use a single devices⟕device_timestamps query so
// Status.LastSeen is set (required before UpdateServiceSideStatus).
func (s *DeviceStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.Device, apply DeviceApplyFunc, opts ...MutateOption) (*domain.Device, *domain.Device, bool, error) {
	cfg := &mutateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	if previous != nil && lo.FromPtr(previous.Metadata.Name) != name {
		previous = nil
	}
	// The joined load supplies the rendered snapshot and LastSeen.
	if cfg.withStoredRendered || cfg.withTimestamp && previous != nil && (previous.Status == nil || previous.Status.LastSeen == nil) {
		previous = nil
	}

	var storedRendered func() (*DeviceRendered, error)
	var loadedServiceConditions *model.ServiceConditions
	if previous != nil {
		// The first attempt uses the caller's snapshot; load the service-owned
		// blob separately so internal fields survive the mutation.
		existing, err := s.loadModel(ctx, orgId, name)
		if err != nil {
			return nil, nil, false, err
		}
		if existing != nil {
			loadedServiceConditions = serviceConditionsData(existing.ServiceConditions)
		}
	}
	hooks := store.MutateHooks[domain.Device]{
		Wrap: func(device *domain.Device) store.ResourceMutation[domain.Device] {
			return &DeviceMutation{Device: device, ServiceConditions: loadedServiceConditions, StoredRendered: storedRendered}
		},
		PersistCreate: func(ctx context.Context, orgId uuid.UUID, m store.ResourceMutation[domain.Device]) (*domain.Device, error) {
			dm := m.(*DeviceMutation)
			if dm.RepositoryRefs == nil && dm.FleetDependencyRefs == nil {
				return s.Create(ctx, orgId, dm.Device, dm.Rendered)
			}
			var created *domain.Device
			err := s.inMutationTransaction(ctx, func(txCtx context.Context) error {
				var createErr error
				if created, createErr = s.Create(txCtx, orgId, dm.Device, dm.Rendered); createErr != nil {
					return createErr
				}
				return s.replaceMutationReferences(txCtx, orgId, name, created, dm)
			})
			if err != nil {
				return nil, err
			}
			return created, nil
		},
		PersistUpdate: func(ctx context.Context, orgId uuid.UUID, _ string, before *domain.Device, m store.ResourceMutation[domain.Device]) (bool, error) {
			dm := m.(*DeviceMutation)
			if dm.RepositoryRefs == nil && dm.FleetDependencyRefs == nil {
				return s.update(ctx, orgId, before, dm.Device, dm.Rendered, dm.PreserveGeneration, dm.ServiceConditions, cfg)
			}
			retry := false
			err := s.inMutationTransaction(ctx, func(txCtx context.Context) error {
				var updateErr error
				if retry, updateErr = s.update(txCtx, orgId, before, dm.Device, dm.Rendered, dm.PreserveGeneration, dm.ServiceConditions, cfg); updateErr != nil {
					return updateErr
				}
				if refsErr := s.replaceMutationReferences(txCtx, orgId, name, before, dm); refsErr != nil {
					retry = strings.Contains(refsErr.Error(), "deadlock")
					return refsErr
				}
				return nil
			})
			return retry, err
		},
	}
	hooks.Load = func(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
		storedRendered = nil
		if cfg.withTimestamp {
			row, err := s.loadWithTimestamp(ctx, orgId, name)
			if errors.Is(err, flterrors.ErrResourceNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			loadedServiceConditions = serviceConditionsData(row.ServiceConditions)
			if cfg.withStoredRendered {
				storedRendered = sync.OnceValues(func() (*DeviceRendered, error) {
					return storedDeviceRendered(ctx, &row.Device)
				})
			}
			return row.ToApiResource()
		}
		row, err := s.loadModel(ctx, orgId, name)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, nil
		}
		loadedServiceConditions = serviceConditionsData(row.ServiceConditions)
		return row.ToApiResource()
	}

	return s.genericStore.Mutate(ctx, orgId, name, previous, hooks, func(m store.ResourceMutation[domain.Device]) error {
		return apply(m.(*DeviceMutation))
	})
}

// UpdateStatusOption configures UpdateStatus.
type UpdateStatusOption func(*updateStatusConfig)

type updateStatusConfig struct {
	merge             StatusMergeFunc
	serviceConditions ServiceConditionsMergeFunc
	statusAndStash    StatusAndStashMergeFunc
	stashSet          bool
	stash             *domain.ApplicationSummaryStash
}

// StatusAndStashMergeFunc returns the status and service-owned application
// summary stash to write, given the device and stash as currently stored. It
// must not modify its inputs.
type StatusAndStashMergeFunc func(current *domain.Device, stash *domain.ApplicationSummaryStash) (*domain.DeviceStatus, *domain.ApplicationSummaryStash, error)

// WithStatusAndStashMerge makes UpdateStatus write the status and application
// summary stash derived from the device and stash loaded for each attempt.
// Both are persisted in the same update. merge runs again after a concurrent
// write forces a retry, so its decision is always based on fresh state.
func WithStatusAndStashMerge(merge StatusAndStashMergeFunc) UpdateStatusOption {
	return func(cfg *updateStatusConfig) { cfg.statusAndStash = merge }
}

// WithApplicationSummaryStashValue replaces the service-owned application
// summary stash in the same update as the status write. A nil stash clears it.
func WithApplicationSummaryStashValue(stash *domain.ApplicationSummaryStash) UpdateStatusOption {
	return func(cfg *updateStatusConfig) {
		cfg.stashSet = true
		cfg.stash = stash
	}
}

// StatusMergeFunc returns the status to write given the device as currently
// stored. It must not modify current.
type StatusMergeFunc func(current *domain.Device) (*domain.DeviceStatus, error)

// WithStatusMerge makes UpdateStatus write the status that merge derives from
// the device loaded for each attempt, instead of the given device's status.
// merge runs again after a concurrent write forces a retry, so its decision is
// always based on the freshly stored device. An error from merge ends
// UpdateStatus without writing anything.
func WithStatusMerge(merge StatusMergeFunc) UpdateStatusOption {
	return func(cfg *updateStatusConfig) { cfg.merge = merge }
}

// ServiceConditionsMergeFunc returns the service-owned conditions to write
// given the device as currently stored and the status being written. It must
// not modify current or status.
type ServiceConditionsMergeFunc func(current *domain.Device, status *domain.DeviceStatus) ([]domain.Condition, error)

// WithServiceConditions makes UpdateStatus replace the stored service-owned
// conditions with the result of merge in the same update as the status write.
// merge runs against the device loaded for each attempt, so its decision is
// always based on the freshly stored device. Other service-owned fields in the
// service_conditions blob are preserved. An error from merge ends UpdateStatus
// without writing anything.
func WithServiceConditions(merge ServiceConditionsMergeFunc) UpdateStatusOption {
	return func(cfg *updateStatusConfig) { cfg.serviceConditions = merge }
}

func storedStatusVersion(device *domain.Device) *int64 {
	if device == nil || device.Status == nil {
		return nil
	}
	return device.Status.AgentStatusVersion
}

func serviceConditionsInStatus(status *domain.DeviceStatus) []domain.Condition {
	if status == nil {
		return []domain.Condition{}
	}
	conditions := lo.Filter(status.Conditions, func(condition domain.Condition, _ int) bool {
		return condition.Type.IsServiceConditionType()
	})
	if conditions == nil {
		return []domain.Condition{}
	}
	return conditions
}

func staleStatusVersion(incoming, stored *int64) bool {
	if incoming == nil {
		return false
	}
	return *incoming <= lo.FromPtr(stored)
}

func (s *DeviceStore) loadCurrentForStatusUpdate(ctx context.Context, orgId uuid.UUID, name string, attempt int, previous *domain.Device, cfg *updateStatusConfig) (*domain.Device, *domain.ApplicationSummaryStash, error) {
	if cfg.statusAndStash != nil {
		// The stash merge needs the service-owned blob, which is not part of the
		// API resource, so always load the model row for this attempt.
		row, err := s.loadWithTimestamp(ctx, orgId, name)
		if err != nil {
			return nil, nil, err
		}
		current, err := row.ToApiResource()
		if err != nil {
			return nil, nil, err
		}
		return current, applicationSummaryStashFromServiceConditions(serviceConditionsData(row.ServiceConditions)), nil
	}
	if attempt == 0 && previous != nil && lo.FromPtr(previous.Metadata.Name) == name {
		return previous, nil, nil
	}
	current, err := s.getWithTimestamp(ctx, orgId, name)
	if err != nil {
		return nil, nil, err
	}
	return current, nil, nil
}

func mergeStatusForUpdate(device, current *domain.Device, currentStash *domain.ApplicationSummaryStash, cfg *updateStatusConfig) (*domain.DeviceStatus, *domain.ApplicationSummaryStash, bool, error) {
	status := device.Status
	var stashToWrite *domain.ApplicationSummaryStash
	stashChanged := false
	if cfg.statusAndStash != nil {
		mergedStatus, mergedStash, err := cfg.statusAndStash(current, currentStash)
		if err != nil {
			return nil, nil, false, err
		}
		status = mergedStatus
		stashToWrite = mergedStash
		stashChanged = true
	} else if cfg.merge != nil {
		mergedStatus, err := cfg.merge(current)
		if err != nil {
			return nil, nil, false, err
		}
		status = mergedStatus
	}
	if cfg.stashSet {
		stashToWrite = cfg.stash
		stashChanged = true
	}
	if status == nil {
		empty := domain.NewDeviceStatus()
		status = &empty
	}
	statusCopy := *status
	status = &statusCopy
	if device.Status != nil && device.Status.AgentStatusVersion != nil {
		version := *device.Status.AgentStatusVersion
		status.AgentStatusVersion = &version
	} else if stored := storedStatusVersion(current); stored != nil {
		// A legacy write must not reset the sequence a newer agent relies on.
		version := *stored
		status.AgentStatusVersion = &version
	}
	return status, stashToWrite, stashChanged, nil
}

func buildServiceConditionsUpdate(cfg *updateStatusConfig, current *domain.Device, status *domain.DeviceStatus, stashToWrite *domain.ApplicationSummaryStash, stashChanged bool) (string, []interface{}, error) {
	expr := ""
	var args []interface{}
	if cfg.serviceConditions != nil {
		conditions, err := cfg.serviceConditions(current, status)
		if err != nil {
			return "", nil, err
		}
		if conditions == nil {
			conditions = []domain.Condition{}
		}
		if !reflect.DeepEqual(serviceConditionsInStatus(current.Status), conditions) {
			data, err := json.Marshal(conditions)
			if err != nil {
				return "", nil, err
			}
			expr = "jsonb_set(COALESCE(service_conditions, '{}'::jsonb), '{conditions}', ?::jsonb)"
			args = append(args, string(data))
		}
	}
	if !stashChanged {
		return expr, args, nil
	}
	if expr == "" {
		expr = "COALESCE(service_conditions, '{}'::jsonb)"
	}
	if stashToWrite == nil || stashToWrite.Summary == nil {
		return fmt.Sprintf("(%s - 'applicationSummary' - 'applicationSummaryVersion')", expr), args, nil
	}
	data, err := json.Marshal(stashToWrite.Summary)
	if err != nil {
		return "", nil, err
	}
	expr = fmt.Sprintf("jsonb_set(%s, '{applicationSummary}', ?::jsonb)", expr)
	args = append(args, string(data))
	if stashToWrite.Version == nil {
		return fmt.Sprintf("(%s - 'applicationSummaryVersion')", expr), args, nil
	}
	versionData, err := json.Marshal(stashToWrite.Version)
	if err != nil {
		return "", nil, err
	}
	expr = fmt.Sprintf("jsonb_set(%s, '{applicationSummaryVersion}', ?::jsonb)", expr)
	args = append(args, string(versionData))
	return expr, args, nil
}

// UpdateStatus writes status + resource_version, so other service-owned status
// fields (DependencySync, delta estimates, …) are left intact unless
// WithServiceConditions or an application-summary stash option updates the
// stored service conditions in the same statement. previous is optional
// (first attempt).
func (s *DeviceStore) UpdateStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device, previous *domain.Device, opts ...UpdateStatusOption) (*domain.Device, *domain.Device, error) {
	if device == nil {
		return nil, nil, flterrors.ErrResourceIsNil
	}
	cfg := updateStatusConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	name := lo.FromPtr(device.Metadata.Name)

	var before, updated *domain.Device
	attempt := 0
	err := store.RetryUpdate(func() (bool, error) {
		current, currentStash, loadErr := s.loadCurrentForStatusUpdate(ctx, orgId, name, attempt, previous, &cfg)
		if loadErr != nil {
			return false, loadErr
		}
		attempt++
		// current is only read below, never mutated, so it's safe to return directly as
		// "before" instead of paying for a full JSON round-trip clone (which would also
		// silently drop Status.LastSeen, since it's tagged json:"-").
		before = current

		// Compare the agent-owned version before any status merge runs, so a
		// stale write is rejected before firmware retention can surface a
		// different error.
		if device.Status != nil && staleStatusVersion(device.Status.AgentStatusVersion, storedStatusVersion(current)) {
			return false, flterrors.ErrStaleStatusVersion
		}

		rv, rvErr := strconv.ParseInt(lo.FromPtr(current.Metadata.ResourceVersion), 10, 64)
		if rvErr != nil {
			return false, flterrors.ErrIllegalResourceVersionFormat
		}
		uid, uidErr := model.UIDFromAPI(current.Metadata.Uid)
		if uidErr != nil {
			return false, uidErr
		}

		status, stashToWrite, stashChanged, mergeErr := mergeStatusForUpdate(device, current, currentStash, &cfg)
		if mergeErr != nil {
			return false, mergeErr
		}

		serviceConditionsExpr, serviceConditionsArgs, err := buildServiceConditionsUpdate(&cfg, current, status, stashToWrite, stashChanged)
		if err != nil {
			return false, err
		}

		mergedDevice := *device
		mergedDevice.Status = status
		toWrite, convertErr := model.NewDeviceFromApiResource(&mergedDevice)
		if convertErr != nil {
			return false, convertErr
		}
		toWrite.OrgID = orgId
		if cfg.merge != nil || cfg.serviceConditions != nil || cfg.statusAndStash != nil || cfg.stashSet {
			// Lets integration tests commit a concurrent write between the merge
			// decision and the conditional update.
			s.genericStore.IntegrationTestCreateOrUpdateCallback()
		}
		updates := map[string]interface{}{
			"status":           toWrite.Status,
			"resource_version": gorm.Expr("resource_version + 1"),
		}
		if serviceConditionsExpr != "" {
			updates["service_conditions"] = gorm.Expr(serviceConditionsExpr, serviceConditionsArgs...)
		}
		// Return the stored service conditions with the CAS update so the API
		// response can merge estimates with the new agent status without a read.
		var returned model.Device
		result := store.WhereObject(s.getDB(ctx).Model(&returned), orgId, uid, name).
			Where("resource_version = ?", rv).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "service_conditions"}}}).
			Updates(updates)
		if result.Error != nil {
			err := store.ErrorFromGormError(result.Error)
			return strings.Contains(err.Error(), "deadlock"), err
		}
		if result.RowsAffected == 0 {
			return true, flterrors.ErrNoRowsUpdated
		}
		statusModel := &model.Device{
			Status:            toWrite.Status,
			ServiceConditions: returned.ServiceConditions,
		}
		mergedStatusResource, err := statusModel.ToApiResource()
		if err != nil {
			return false, err
		}
		next := *current
		next.Status = mergedStatusResource.Status
		if next.Status != nil && device.Status != nil {
			next.Status.LastSeen = device.Status.LastSeen
		}
		next.Metadata.ResourceVersion = lo.ToPtr(strconv.FormatInt(rv+1, 10))
		updated = &next
		return false, nil
	})
	return updated, before, err
}

// ReplaceServiceOwnedStatus persists the service-owned portions of a device's
// status while retaining the rest of the resource from the CAS-fresh row.
// Callers provide a device loaded by the service layer and may update service
// conditions (for example, delta-preparing) without changing the desired spec
// or agent-owned status fields.
func (s *DeviceStore) ReplaceServiceOwnedStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device) (*domain.Device, *domain.Device, error) {
	if device == nil || device.Metadata.Name == nil {
		return nil, nil, flterrors.ErrResourceIsNil
	}
	name := *device.Metadata.Name
	updated, before, _, err := s.Mutate(ctx, orgId, name, nil, func(m *DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		if device.Status == nil {
			return nil
		}
		if m.Device.Status == nil {
			m.Device.Status = &domain.DeviceStatus{}
		}
		m.Device.Status.Conditions = device.Status.Conditions
		m.Device.Status.DeltaGeneration = device.Status.DeltaGeneration
		return nil
	}, WithTimestamp())
	return updated, before, err
}

// UpdateAnnotationsOption configures UpdateAnnotations.
type UpdateAnnotationsOption func(*updateAnnotationsConfig)

type updateAnnotationsConfig struct {
	merge AnnotationMergeFunc
}

// AnnotationMergeFunc returns the annotations to merge and the keys to delete,
// given the device as currently stored. It must not modify current.
type AnnotationMergeFunc func(current *domain.Device) (map[string]string, []string, error)

// WithAnnotationMerge makes UpdateAnnotations merge what merge derives from the
// device loaded for each attempt, instead of the given maps. merge runs again
// after a concurrent write forces a retry, so an annotation whose new value is
// a function of its stored value is always computed from the value the write
// is actually applied to. An error from merge ends UpdateAnnotations without
// writing anything.
func WithAnnotationMerge(merge AnnotationMergeFunc) UpdateAnnotationsOption {
	return func(cfg *updateAnnotationsConfig) { cfg.merge = merge }
}

// annotationsToWrite resolves one attempt's merge inputs against the device
// that attempt loaded, and returns the annotations to store.
func annotationsToWrite(current *domain.Device, annotations map[string]string, deleteKeys []string, merge AnnotationMergeFunc) (map[string]string, error) {
	if merge != nil {
		var err error
		if annotations, deleteKeys, err = merge(current); err != nil {
			return nil, err
		}
	}
	return store.MergeAnnotations(current.Metadata.Annotations, annotations, deleteKeys), nil
}

// UpdateAnnotations merges annotations via Mutate.
func (s *DeviceStore) UpdateAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string, opts ...UpdateAnnotationsOption) error {
	cfg := updateAnnotationsConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	_, _, _, err := s.Mutate(ctx, orgId, name, nil, func(m *DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		merged, err := annotationsToWrite(m.Device, annotations, deleteKeys, cfg.merge)
		if err != nil {
			return err
		}
		m.Device.Metadata.Annotations = &merged
		return nil
	})
	return err
}

// Create inserts a device. No events; callers fire their own callbacks.
// rendered is optional storage-only column data (nil on normal creates).
func (s *DeviceStore) Create(ctx context.Context, orgId uuid.UUID, device *domain.Device, rendered *DeviceRendered) (*domain.Device, error) {
	if device == nil {
		return nil, flterrors.ErrResourceIsNil
	}
	deviceModel, err := model.NewDeviceFromApiResource(device)
	if err != nil {
		return nil, err
	}
	deviceModel.OrgID = orgId
	deviceModel.Generation = lo.ToPtr(int64(1))
	deviceModel.ResourceVersion = lo.ToPtr(int64(1))
	if rendered != nil {
		cfg := rendered.Config
		if strings.TrimSpace(cfg) == "" {
			cfg = "[]"
		}
		deviceModel.RenderedConfig = model.MakeJSONField(json.RawMessage(cfg))
		resources := rendered.ConfigResources
		if strings.TrimSpace(resources) == "" {
			resources = "[]"
		}
		deviceModel.RenderedConfigResources = model.MakeJSONField(json.RawMessage(resources))
		apps := rendered.Applications
		if strings.TrimSpace(apps) == "" {
			apps = "[]"
		}
		deviceModel.RenderedApplications = model.MakeJSONField(json.RawMessage(apps))
		deviceModel.RenderedOs = model.MakeJSONField(renderedOsSpec(rendered))
		deviceModel.RenderedUpdatePolicy = model.MakeJSONField(rendered.UpdatePolicy)
		deviceModel.RenderTimestamp = time.Now()
		applyRenderedDeltaEstimates(deviceModel, rendered.DeltaEstimates)
	}

	result := s.getDB(ctx).Create(deviceModel)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return deviceModel.ToApiResource()
}

// Update writes a device update. Returns retry=true on lost optimistic lock / deadlock.
// rendered is optional; when nil, rendered_* columns are left unchanged.
func (s *DeviceStore) Update(ctx context.Context, orgId uuid.UUID, before, device *domain.Device, rendered *DeviceRendered, preserveGeneration bool) (bool, error) {
	return s.update(ctx, orgId, before, device, rendered, preserveGeneration, nil, &mutateConfig{})
}

// mergeInternalServiceConditions copies service-owned fields that are not
// part of the API resource onto a model built from an API resource.
func mergeInternalServiceConditions(device *model.Device, serviceConditions *model.ServiceConditions) {
	if serviceConditions == nil {
		return
	}
	device.ServiceConditions.Data.ApplicationSummary = serviceConditions.ApplicationSummary
	device.ServiceConditions.Data.ApplicationSummaryVersion = serviceConditions.ApplicationSummaryVersion
}

// preserveInternalServiceConditions carries service-owned fields that are not
// part of the API resource across a model conversion.
func (s *DeviceStore) preserveInternalServiceConditions(ctx context.Context, orgId uuid.UUID, name string, device *model.Device, serviceConditions *model.ServiceConditions) error {
	if serviceConditions == nil {
		existingModel, err := s.loadModel(ctx, orgId, name)
		if err != nil {
			return err
		}
		if existingModel != nil {
			serviceConditions = serviceConditionsData(existingModel.ServiceConditions)
		}
	}
	mergeInternalServiceConditions(device, serviceConditions)
	return nil
}

func (s *DeviceStore) update(ctx context.Context, orgId uuid.UUID, before, device *domain.Device, rendered *DeviceRendered, preserveGeneration bool, serviceConditions *model.ServiceConditions, cfg *mutateConfig) (bool, error) {
	existing, err := model.NewDeviceFromApiResource(before)
	if err != nil {
		return false, err
	}
	if existing.UID, err = model.UIDFromAPI(before.Metadata.Uid); err != nil {
		return false, err
	}
	existing.OrgID = orgId

	fromAPI, err := model.NewDeviceFromApiResource(device)
	if err != nil {
		return false, err
	}
	fromAPI.OrgID = orgId
	if err := s.preserveInternalServiceConditions(ctx, orgId, existing.Name, fromAPI, serviceConditions); err != nil {
		return false, err
	}
	if cfg.preserveOmittedManagedLabels {
		if err := s.preserveOmittedManagedLabels(ctx, orgId, existing, fromAPI, device, cfg.explicitLabelRemovalPaths); err != nil {
			return false, err
		}
	}
	if rendered != nil {
		applyRenderedDeltaEstimates(fromAPI, rendered.DeltaEstimates)
	} else {
		preserveDeltaEstimatesFromSnapshot(fromAPI, existing)
	}
	var renderedStatus *domain.DeviceStatus
	if rendered != nil {
		updatedResource, err := fromAPI.ToApiResource()
		if err != nil {
			return false, err
		}
		renderedStatus = updatedResource.Status
	}

	// Prefer API-level Spec comparison so generation tracks the same Spec delta
	// that event emission uses (HasSameSpecAs alone can miss union/ref changes
	// if model conversion ever loses fields).
	generation := lo.FromPtr(existing.Generation)
	if !preserveGeneration {
		apiSpecChanged := before != nil && device != nil &&
			!domain.DeviceSpecsAreEqual(lo.FromPtr(before.Spec), lo.FromPtr(device.Spec))
		if apiSpecChanged || !fromAPI.HasSameSpecAs(existing) {
			generation++
		}
	}

	updates := map[string]interface{}{
		"spec":               fromAPI.Spec,
		"alias":              fromAPI.Alias,
		"labels":             model.MakeJSONMap(fromAPI.Labels),
		"annotations":        model.MakeJSONMap(fromAPI.Annotations),
		"owner":              fromAPI.Owner,
		"owner_uid":          fromAPI.OwnerUID,
		"generation":         generation,
		"status":             fromAPI.Status,
		"service_conditions": fromAPI.ServiceConditions,
		"resource_version":   gorm.Expr("resource_version + 1"),
	}
	if rendered != nil {
		// *string so encryptMap treats rendered blobs as opaque JSON (arrays), not nested maps.
		cfg := rendered.Config
		if strings.TrimSpace(cfg) == "" {
			cfg = "[]"
		}
		apps := rendered.Applications
		if strings.TrimSpace(apps) == "" {
			apps = "[]"
		}
		resources := rendered.ConfigResources
		if strings.TrimSpace(resources) == "" {
			resources = "[]"
		}
		updates["rendered_config_resources"] = &resources
		updates["rendered_config"] = &cfg
		updates["rendered_applications"] = &apps
		updates["rendered_os"] = model.MakeJSONField(renderedOsSpec(rendered))
		updates["rendered_update_policy"] = model.MakeJSONField(rendered.UpdatePolicy)
		updates["render_timestamp"] = time.Now()
	}

	decommissionCleanup := cfg.allowDecommissionManagedLabelCleanup && device != nil &&
		device.Status != nil && device.Status.Lifecycle.Status == domain.DeviceLifecycleStatusDecommissioning &&
		len(lo.FromPtr(device.Metadata.Labels)) == 0
	if !decommissionCleanup {
		if err := s.rejectManagedLabelChanges(ctx, existing, map[string]string(existing.Labels), map[string]string(fromAPI.Labels)); err != nil {
			return false, err
		}
	}
	result := store.WhereObject(s.getDB(ctx).Model(&model.Device{}), orgId, existing.UID, existing.Name).
		Where("resource_version = ?", lo.FromPtr(existing.ResourceVersion)).Updates(updates)
	if result.Error != nil {
		return updateFailure(ctx, result.Error, existing, fromAPI)
	}
	if result.RowsAffected == 0 {
		return true, flterrors.ErrNoRowsUpdated
	}

	if renderedStatus != nil {
		if device.Status != nil {
			renderedStatus.LastSeen = device.Status.LastSeen
		}
		device.Status = renderedStatus
	}
	device.Metadata.Generation = lo.ToPtr(generation)
	device.Metadata.ResourceVersion = lo.ToPtr(strconv.FormatInt(lo.FromPtr(existing.ResourceVersion)+1, 10))
	return false, nil
}

// updateFailure reports whether a failed update should be repeated.
func updateFailure(ctx context.Context, err error, existing, updated *model.Device) (bool, error) {
	if updated.OwnerUID != nil && errors.Is(err, gorm.ErrForeignKeyViolated) {
		// The deletion of the owner clears owner_uid without a new resource_version.
		kept := *updated.OwnerUID == lo.FromPtr(existing.OwnerUID)
		return kept && !store.InTransaction(ctx), flterrors.ErrOwnerNotFound
	}
	err = store.ErrorFromGormError(err)
	return strings.Contains(err.Error(), "deadlock"), err
}

// preserveDeltaEstimatesFromSnapshot keeps delta estimates service-owned for
// non-render updates, including when the stored snapshot has no estimates.
func preserveDeltaEstimatesFromSnapshot(updated, existing *model.Device) {
	serviceConditions := model.ServiceConditions{}
	if updated.ServiceConditions != nil {
		serviceConditions = updated.ServiceConditions.Data
	}
	// Copy the value unconditionally: nil in the snapshot must clear any
	// caller-supplied estimates extracted from the mutated API status. The
	// resource-version check retries if the snapshot changed during this update.
	if existing != nil && existing.ServiceConditions != nil {
		serviceConditions.DeltaEstimates = existing.ServiceConditions.Data.DeltaEstimates
	} else {
		serviceConditions.DeltaEstimates = nil
	}
	updated.ServiceConditions = model.MakeJSONField(serviceConditions)
}

func (s *DeviceStore) getWithTimestamp(ctx context.Context, orgId uuid.UUID, name string, opts ...model.APIResourceOption) (*domain.Device, error) {
	row, err := s.loadWithTimestamp(ctx, orgId, name)
	if err != nil {
		return nil, err
	}
	return row.ToApiResource(opts...)
}

func (s *DeviceStore) loadWithTimestamp(ctx context.Context, orgId uuid.UUID, name string) (*model.DeviceWithTimestamp, error) {
	var deviceModel model.DeviceWithTimestamp
	// LEFT JOIN so a devices row without a device_timestamps row still loads
	// (LastSeen nil → disconnected), instead of masquerading as not-found/create.
	device := s.getDB(ctx).Raw(`SELECT d.*, dt.last_seen
          FROM devices d
          LEFT JOIN device_timestamps dt ON dt.device_uid = d.uid
          WHERE d.org_id = ? AND d.name = ? AND d.deleted_at is NULL`, orgId, name).Scan(&deviceModel)
	if device.Error != nil {
		return nil, store.ErrorFromGormError(device.Error)
	}
	if device.RowsAffected == 0 {
		return nil, flterrors.ErrResourceNotFound
	}
	return &deviceModel, nil
}

func storedDeviceRendered(ctx context.Context, row *model.Device) (*DeviceRendered, error) {
	if row.Annotations[domain.DeviceAnnotationRenderedVersion] == "" {
		return nil, nil
	}
	config, apps, resources, err := row.DecryptRenderedFields(ctx)
	if err != nil {
		return nil, err
	}
	rendered := &DeviceRendered{Config: string(config), Applications: string(apps), ConfigResources: string(resources)}
	if row.RenderedOs != nil {
		rendered.OsImage = row.RenderedOs.Data.Image
		rendered.DeltaImage = row.RenderedOs.Data.DeltaImage
	}
	if row.RenderedUpdatePolicy != nil {
		rendered.UpdatePolicy = row.RenderedUpdatePolicy.Data
	}
	if row.ServiceConditions != nil && row.ServiceConditions.Data.DeltaEstimates != nil {
		stored := row.ServiceConditions.Data.DeltaEstimates
		rendered.DeltaEstimates = &DeviceDeltaEstimates{
			ApplicationDeltaSizes: make(map[string]*string, len(stored.Applications)),
		}
		if stored.OS != nil {
			rendered.DeltaEstimates.OSDeltaSize = stored.OS.DeltaSize
		}
		for name, estimate := range stored.Applications {
			rendered.DeltaEstimates.ApplicationDeltaSizes[name] = estimate.DeltaSize
		}
	}
	return rendered, nil
}

func (s *DeviceStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	return s.genericStore.Get(ctx, orgId, name)
}

func (s *DeviceStore) GetWithTimestamp(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	return s.getWithTimestamp(ctx, orgId, name)
}

// loadModel loads the raw device model, including service-owned columns that
// are not part of the API resource.
func (s *DeviceStore) loadModel(ctx context.Context, orgId uuid.UUID, name string) (*model.Device, error) {
	var deviceModel model.Device
	result := s.getDB(ctx).Where("org_id = ? AND name = ?", orgId, name).Take(&deviceModel)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, store.ErrorFromGormError(result.Error)
	}
	return &deviceModel, nil
}

func serviceConditionsData(sc *model.JSONField[model.ServiceConditions]) *model.ServiceConditions {
	if sc == nil {
		return nil
	}
	return &sc.Data
}

func applicationSummaryStashFromServiceConditions(sc *model.ServiceConditions) *domain.ApplicationSummaryStash {
	if sc == nil || (sc.ApplicationSummary == nil && sc.ApplicationSummaryVersion == nil) {
		return nil
	}
	return &domain.ApplicationSummaryStash{
		Summary: sc.ApplicationSummary,
		Version: sc.ApplicationSummaryVersion,
	}
}

func (s *DeviceStore) GetWithTimestampAndStash(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, *domain.ApplicationSummaryStash, error) {
	row, err := s.loadWithTimestamp(ctx, orgId, name)
	if err != nil {
		return nil, nil, err
	}
	device, err := row.ToApiResource()
	if err != nil {
		return nil, nil, err
	}
	return device, applicationSummaryStashFromServiceConditions(serviceConditionsData(row.ServiceConditions)), nil
}

func (s *DeviceStore) List(ctx context.Context, orgId uuid.UUID, listParams DeviceListParams) (*domain.DeviceList, error) {
	var devices []model.Device
	var nextContinue *string
	var numRemaining *int64

	listQueryOpts := []store.ListQueryOption(nil)
	if listParams.CveID != nil {
		// Joining vulnerability_findings exposes its "status" column alongside devices.status JSON.
		// CompositeSelectorResolver qualifies selector SQL as devices.* so it is unambiguous.
		r, err := selector.NewCompositeSelectorResolver(&model.Device{})
		if err != nil {
			return nil, err
		}
		listQueryOpts = append(listQueryOpts, store.WithSelectorResolver(r))
	}

	// Build base query with selectors
	baseQuery, err := store.ListQuery(&model.Device{}, listQueryOpts...).Build(ctx, s.getDB(ctx), orgId, listParams.ListParams)
	if err != nil {
		return nil, err
	}

	// Apply CVE filter if specified
	if listParams.CveID != nil {
		baseQuery = s.applyCveFilter(baseQuery, *listParams.CveID)
	}

	// Device model has a spec column
	baseQuery = baseQuery.Where("spec IS NOT NULL")

	if len(listParams.UpdateStages) > 0 {
		predicates := make([]string, 0, len(listParams.UpdateStages))
		args := []any{"Updating"}
		for _, stage := range listParams.UpdateStages {
			predicate, predicateArgs, err := updateStagePredicate(stage)
			if err != nil {
				return nil, err
			}
			predicates = append(predicates, predicate)
			args = append(args, predicateArgs...)
		}
		baseQuery = baseQuery.Where("devices.status->'updated'->>'status' = ? AND ("+strings.Join(predicates, " OR ")+")", args...)
		baseQuery = baseQuery.Where(`EXISTS (SELECT 1 FROM device_timestamps dt
			WHERE dt.device_uid = devices.uid AND dt.last_seen >= ?)`,
			time.Now().UTC().Add(-domain.DeviceDisconnectedTimeout))
	}

	// Create query for fetching with pagination
	query := baseQuery.Session(&gorm.Session{})
	if listParams.Limit > 0 {
		query = store.AddPaginationToQuery(query, listParams.Limit+1, listParams.Continue, listParams.ListParams)
	}

	// Execute query
	result := query.Find(&devices)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}

	// Handle continue token if we got more than requested
	if listParams.Limit > 0 && len(devices) > listParams.Limit {
		lastIndex := len(devices) - 1
		lastItem := devices[lastIndex]
		columns, _, _ := getSortColumns(listParams.ListParams)

		// Build values for continue token
		continueValues := make([]string, len(columns))
		for i, col := range columns {
			switch col {
			case store.SortByName:
				continueValues[i] = lastItem.Name
			case store.SortByCreatedAt:
				continueValues[i] = lastItem.CreatedAt.Format(time.RFC3339Nano)
			default:
				continueValues[i] = ""
			}
		}

		devices = devices[:lastIndex]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = store.CountRemainingItems(baseQuery, continueValues, listParams.ListParams)
		}

		nextContinue = store.BuildContinueString(continueValues, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	ret, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	if err != nil {
		return nil, err
	}
	return &ret, nil
}

// applyCveFilter adds a join with vulnerability_findings to filter devices by CVE ID.
func (s *DeviceStore) applyCveFilter(query *gorm.DB, cveID string) *gorm.DB {
	return query.Joins(
		"JOIN vulnerability_findings ON devices.status->'os'->>'imageDigest' = vulnerability_findings.image_digest",
	).Where("vulnerability_findings.cve_id = ?", strings.ToUpper(cveID))
}

func updateStagePredicate(stage string) (string, []any, error) {
	if stage == string(domain.UpdateStageUnavailable) {
		known := domain.ActiveUpdateStages()
		predicates := make([]string, 0, len(known))
		var args []any
		for _, value := range known {
			predicate, stageArgs, err := updateStageReasonPredicate(string(value))
			if err != nil {
				return "", nil, err
			}
			predicates = append(predicates, predicate)
			args = append(args, stageArgs...)
		}
		return "(NOT (" + strings.Join(predicates, " OR ") + "))", args, nil
	}
	predicate, args, err := updateStageReasonPredicate(stage)
	if err != nil {
		return "", nil, err
	}
	// The agent reports one Updating condition. Use indexed JSONB containment
	// instead of expanding the conditions array for every candidate device.
	return predicate, args, nil
}

func updateStageReasonPredicate(stage string) (string, []any, error) {
	reason, ok := domain.UpdateStage(stage).Reason()
	if !ok {
		return "", nil, fmt.Errorf("unsupported update stage %q", stage)
	}
	condition := fmt.Sprintf(`{"conditions":[{"type":"Updating","status":"True","reason":"%s"}]}`, reason)
	predicate := "devices.status @> ?::jsonb"
	if stage == string(domain.UpdateStageRebooting) {
		// Older agents also use this reason during rollback; require explicit direction support.
		return "(" + predicate + " AND devices.status @> ?::jsonb)", []any{condition, `{"systemInfo":{"rebootDirectionSupported":true}}`}, nil
	}
	return "(" + predicate + ")", []any{condition}, nil
}

func (s *DeviceStore) ListConnectivityChanged(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, cutoffTime time.Time) (*domain.DeviceList, error) {
	var nextContinue *string
	var numRemaining *int64
	var devices []model.DeviceWithTimestamp
	queryStr := `SELECT d.*, dt.last_seen
          FROM devices d, device_timestamps dt
          WHERE d.org_id = ? AND d.deleted_at is NULL AND dt.device_uid = d.uid AND ((dt.last_seen < ? AND d.status->'summary'->>'status' != ?)
          OR (dt.last_seen >= ? AND d.status->'summary'->>'status' = ?))`

	args := []interface{}{
		orgId,
		cutoffTime,
		domain.DeviceSummaryStatusUnknown,
		cutoffTime,
		domain.DeviceSummaryStatusUnknown,
	}

	if listParams.Continue != nil && len(listParams.Continue.Names) == 1 {
		queryStr += ` AND d.name >= ? `
		args = append(args, listParams.Continue.Names[0])
	}

	queryStr += ` order by d.name `

	if listParams.Limit > 0 {
		queryStr += ` limit ?`
		args = append(args, listParams.Limit+1)
	}

	if err := s.getDB(ctx).Raw(queryStr, args...).Scan(&devices).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	// If we got more than the user requested, remove one record and calculate "continue"
	if listParams.Limit > 0 && len(devices) > listParams.Limit {
		lastIndex := len(devices) - 1
		lastItem := devices[lastIndex]
		continueValues := []string{lastItem.Name}

		devices = devices[:lastIndex]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			countQuery, err := store.ListQuery(&model.Device{}).Build(ctx, s.getDB(ctx), orgId, listParams)
			if err != nil {
				return nil, err
			}
			numRemainingVal = store.CountRemainingItems(countQuery, continueValues, listParams)
		}

		nextContinue = store.BuildContinueString(continueValues, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	ret, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	if err != nil {
		return nil, err
	}

	return lo.ToPtr(ret), nil
}

func (s *DeviceStore) Labels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (domain.LabelList, error) {
	var labels []model.DeviceLabel

	resolver, err := selector.NewCompositeSelectorResolver(&model.DeviceLabel{}, &model.Device{})
	if err != nil {
		return nil, fmt.Errorf("failed to create selector resolver: %w", err)
	}

	query, err := store.ListQuery(model.Device{}, store.WithSelectorResolver(resolver)).BuildNoOrder(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return nil, err
	}

	query = query.Select("DISTINCT device_labels.label_key, device_labels.label_value").
		Joins("JOIN device_labels ON device_labels.device_uid = devices.uid")

	if listParams.Limit > 0 {
		query = query.Limit(listParams.Limit)
	}

	if err := query.Find(&labels).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	labelStrings := make([]string, len(labels))
	for i, label := range labels {
		labelStrings[i] = fmt.Sprintf("%s=%s", label.LabelKey, label.LabelValue)
	}

	return labelStrings, nil
}

func (s *DeviceStore) Delete(ctx context.Context, orgId uuid.UUID, name string, eventCallback store.EventCallback) (uuid.UUID, error) {
	var uid uuid.UUID
	err := s.getDB(ctx).Transaction(func(innerTx *gorm.DB) error {
		// Delete the device
		var err error
		uid, err = store.DeleteReturningUID(innerTx.Unscoped().Where("org_id = ? AND name = ?", orgId, name), &model.Device{})
		if err != nil {
			return err
		}

		// Delete associated enrollment requests
		if err := innerTx.Unscoped().
			Table("enrollment_requests").
			Where("org_id = ? AND name = ? AND spec IS NOT NULL", orgId.String(), name).
			Delete(nil).Error; err != nil {
			return store.ErrorFromGormError(err)
		}

		// Purge enrollment hook notify secrets (uses device_name, not name)
		if err := innerTx.
			Where("org_id = ? AND device_name = ?", orgId, name).
			Delete(&model.EnrollmentHookNotifySecret{}).Error; err != nil {
			return store.ErrorFromGormError(err)
		}

		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	if uid != uuid.Nil && eventCallback != nil {
		deleted := &domain.Device{Metadata: domain.ObjectMeta{Name: &name, Uid: model.UIDToAPI(uid)}}
		s.callEventCallback(ctx, eventCallback, orgId, name, deleted, nil, false, nil)
	}
	return uid, nil
}

func (s *DeviceStore) Count(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, error) {
	query, err := store.ListQuery(&model.Device{}).Build(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return 0, err
	}
	var devicesCount int64
	if err := query.Count(&devicesCount).Error; err != nil {
		return 0, store.ErrorFromGormError(err)
	}
	return devicesCount, nil
}

// firmwareHoldSQL is true for a device row with desired firmware or with a
// firmware attempt whose phase is not terminal, as domain.DeviceRequiresFirmwareHold
// decides for a loaded device: a missing, empty or unknown phase counts as
// outstanding, and JSON null counts as absent.
var firmwareHoldSQL = fmt.Sprintf(`(COALESCE(jsonb_typeof(spec -> 'firmware'), 'null') <> 'null' OR
	(COALESCE(jsonb_typeof(status -> 'firmware' -> 'attempt'), 'null') <> 'null' AND
	COALESCE(status -> 'firmware' -> 'attempt' ->> 'phase', '') NOT IN ('%s', '%s', '%s')))`,
	domain.FirmwareAttemptPhaseSucceeded, domain.FirmwareAttemptPhaseFailed, domain.FirmwareAttemptPhaseCanceled)

var capabilityBlockedSQL = fmt.Sprintf(`COALESCE(service_conditions->'conditions' @> '[{"type":"%s","status":"%s"}]'::jsonb, false)`,
	domain.ConditionTypeDeviceAgentCompatible, domain.ConditionStatusFalse)

// CompletionCounts counts devices eligible to complete the rollout batch, excluding capability-blocked devices.
// The result is a count of devices grouped by some fields:
// - rendered_template_version: taken from the annotation 'device-controller/renderedTemplateVersion'
// - summary_status: taken from the field 'status.summary.status'
// - updating_reason: it is the reason field from a condition having type 'Updating'
// - same_rendered_version: it is the result of comparison for equality between the annotation 'device-controller/renderedVersion' and the field 'status.config.renderedVersion', and is false for a device held because of its firmware state (see firmwareHoldSQL), which stays in the counts but never completes successfully
// - update_timed_out: it is a boolean value indicating if the update of the device has been timed out
func (s *DeviceStore) CompletionCounts(ctx context.Context, orgId, fleetUID uuid.UUID, templateVersion string, updateTimeout *time.Duration) ([]domain.DeviceCompletionCount, error) {
	var (
		results            []domain.DeviceCompletionCount
		updateTimeoutValue any
	)

	if updateTimeout != nil {
		updateTimeoutValue = gorm.Expr("render_timestamp < ?", time.Now().Add(-(*updateTimeout)))
	} else {
		updateTimeoutValue = gorm.Expr("false")
	}
	err := s.getDB(ctx).Raw(fmt.Sprintf(`select count(*) as count,
                                 (status -> 'config' ->> 'renderedVersion' = annotations->>'%s') AND NOT %s AS same_rendered_version,
                                 elem ->> 'reason' as updating_reason,
                                 annotations->>'%s' = ? as same_template_version,
								 ? as update_timed_out
                          from devices d LEFT JOIN LATERAL (
                            SELECT elem
						    FROM jsonb_array_elements(d.status->'conditions') AS elem
						    WHERE elem->>'type' = 'Updating'
						    LIMIT 1
							) subquery ON TRUE
						     where
						        org_id = ? and owner_uid = ? and annotations ? '%s' and deleted_at is null and not %s
						        group by same_rendered_version, updating_reason, same_template_version, update_timed_out`,
		domain.DeviceAnnotationRenderedVersion, firmwareHoldSQL, domain.DeviceAnnotationRenderedTemplateVersion, domain.DeviceAnnotationSelectedForRollout, capabilityBlockedSQL),
		templateVersion,
		updateTimeoutValue,
		orgId,
		fleetUID,
		gorm.Expr("?")).Scan(&results).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return results, nil
}

func (s *DeviceStore) unmarkRolloutSelection(ctx context.Context, orgId, fleetUID uuid.UUID) (bool, error) {
	err := s.getDB(ctx).Model(&model.Device{}).Where("org_id = ? and owner_uid = ? and annotations ? ?",
		orgId, fleetUID, gorm.Expr("?"), domain.DeviceAnnotationSelectedForRollout).Updates(map[string]any{
		"annotations":      gorm.Expr("annotations - ?", domain.DeviceAnnotationSelectedForRollout),
		"resource_version": gorm.Expr("resource_version + 1"),
	}).Error
	err = store.ErrorFromGormError(err)
	if err != nil {
		return strings.Contains(err.Error(), "deadlock"), err
	}
	return false, nil
}

// UnmarkRolloutSelection unmarks all previously marked devices for rollout in a fleet
func (s *DeviceStore) UnmarkRolloutSelection(ctx context.Context, orgId, fleetUID uuid.UUID) error {
	return store.RetryUpdate(func() (bool, error) {
		return s.unmarkRolloutSelection(ctx, orgId, fleetUID)
	})
}

func (s *DeviceStore) markRolloutSelection(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, limit *int) (bool, error) {
	query, err := store.ListQuery(&model.Device{}).Build(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return false, err
	}
	if limit != nil {
		query = query.Limit(*limit)
		query = s.getDB(ctx).Model(&model.Device{}).Where("org_id = ? AND uid IN (?)", orgId,
			query.Select("uid"))
	}
	err = query.Updates(map[string]any{
		"annotations":      gorm.Expr(fmt.Sprintf(`jsonb_set(COALESCE(annotations, '{}'::jsonb), '{%s}', '""')`, domain.DeviceAnnotationSelectedForRollout)),
		"resource_version": gorm.Expr("resource_version + 1")}).Error
	err = store.ErrorFromGormError(err)
	if err != nil {
		return strings.Contains(err.Error(), "deadlock"), err
	}
	return false, nil
}

// MarkRolloutSelection marks all devices that can be filtered by the list params.  If limit is provided then the number of marked devices
// will not be greater than the provided limit.
func (s *DeviceStore) MarkRolloutSelection(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, limit *int) error {
	return store.RetryUpdate(func() (bool, error) {
		return s.markRolloutSelection(ctx, orgId, listParams, limit)
	})
}

// labelKeyToSymbol transforms a label key to a valid postgres symbol.
func labelKeyToSymbol(labelKey string) string {
	var builder strings.Builder
	for _, c := range labelKey {
		switch c {
		case '.':
			builder.WriteString("_dot_")
		case '-':
			builder.WriteString("_dash_")
		case '/':
			builder.WriteString("_slash_")
		default:
			builder.WriteRune(c)
		}
	}
	return builder.String()
}

func quoteIdentifier(name string) string {
	end := strings.IndexRune(name, 0)
	if end > -1 {
		name = name[:end]
	}
	return `"` + strings.Replace(name, `"`, `""`, -1) + `"`
}

// CountByLabels is used for rollout policy disruption budget to provide device count values grouped by the label values.
func (s *DeviceStore) CountByLabels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, groupBy []string) ([]map[string]any, error) {
	query, err := store.ListQuery(&model.Device{}).BuildNoOrder(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return nil, err
	}

	selectList := lo.RepeatBy(len(groupBy), func(_ int) string { return "labels ->> ? as ?" })
	countByCondition := "count(case when ? then 1 end) as ?"
	selectList = append(selectList,
		"count(*) as total",
		countByCondition,
		countByCondition)

	labelSymbols := lo.Map(groupBy, func(s string, _ int) string { return labelKeyToSymbol(s) })

	args := lo.Interleave(lo.ToAnySlice(groupBy), lo.Map(labelSymbols, func(s string, _ int) any { return gorm.Expr(quoteIdentifier(s)) }))
	args = append(args, gorm.Expr("status -> 'summary' ->> 'status' <> 'Unknown'"), gorm.Expr("connected"))
	args = append(args, gorm.Expr("status -> 'summary' ->> 'status' <> 'Unknown' and status -> 'config' ->> 'renderedVersion' <> annotations ->> ? and not "+capabilityBlockedSQL,
		domain.DeviceAnnotationRenderedVersion), gorm.Expr("busy_connected"))

	query.Select(strings.Join(selectList, ","), args...)
	for _, g := range labelSymbols {
		query = query.Group(quoteIdentifier(g))
	}
	var results []map[string]any
	err = query.Scan(&results).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	ret := lo.Map(results, func(m map[string]any, _ int) map[string]any {
		return lo.SliceToMap(append(groupBy, "total", "connected", "busy_connected"), func(s string) (string, any) {
			return s, m[labelKeyToSymbol(s)]
		})
	})
	return ret, nil
}

func (s *DeviceStore) Summary(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.DevicesSummary, error) {
	query, err := store.ListQuery(&model.Device{}).Build(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return nil, err
	}

	var devicesCount int64
	if err := query.Count(&devicesCount).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	statusCount, err := store.CountStatusList(ctx, query,
		"status.applicationsSummary.status",
		"status.summary.status",
		"status.updated.status",
		store.OsModeStatusSelector)
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	applicationStatus := statusCount.List("status.applicationsSummary.status")
	summaryStatus := statusCount.List("status.summary.status")
	updateStatus := statusCount.List("status.updated.status")
	osModeStatus := statusCount.List(store.OsModeStatusSelector)
	return &domain.DevicesSummary{
		Total:             devicesCount,
		ApplicationStatus: applicationStatus,
		SummaryStatus:     summaryStatus,
		UpdateStatus:      updateStatus,
		Capabilities:      model.NewDevicesSummaryCapabilities(osModeStatus),
	}, nil
}

func (s *DeviceStore) healthcheck(ctx context.Context, orgId uuid.UUID, names []string) (bool, error) {
	// Handle empty device list gracefully
	if len(names) == 0 {
		return false, nil
	}

	result := s.getDB(ctx).Model(&model.DeviceTimestamp{}).Where("org_id = ? and name in (?)", orgId, names).Update(
		"last_seen", time.Now().UTC())
	err := store.ErrorFromGormError(result.Error)
	if err != nil {
		return strings.Contains(err.Error(), "deadlock"), err
	}

	return false, nil
}

func (s *DeviceStore) Healthcheck(ctx context.Context, orgId uuid.UUID, names []string) error {
	return store.RetryUpdate(func() (bool, error) {
		return s.healthcheck(ctx, orgId, names)
	})
}

// ProcessAwaitingReconnectAnnotation processes the AwaitingReconnect annotation for a specific device
// This is called from GetRenderedDevice when a device connects and has the awaiting-reconnect annotation
// Returns true if the device was moved to conflict paused state, false otherwise
func (s *DeviceStore) ProcessAwaitingReconnectAnnotation(ctx context.Context, orgId uuid.UUID, deviceName string, deviceReportedVersion *string) (uid uuid.UUID, conflictPaused bool, err error) {
	err = store.RetryUpdate(func() (retry bool, err error) {
		retry, uid, conflictPaused, err = s.processAwaitingReconnectAnnotation(ctx, orgId, deviceName, deviceReportedVersion)
		return retry, err
	})
	return uid, conflictPaused, err
}

func (s *DeviceStore) processAwaitingReconnectAnnotation(ctx context.Context, orgId uuid.UUID, deviceName string, deviceReportedVersion *string) (retry bool, uid uuid.UUID, conflictPaused bool, err error) {
	s.log.Infof("Starting processAwaitingReconnectAnnotation for device %s (orgId: %s)", deviceName, orgId)

	// First, get the device to check its current annotations
	var device model.Device
	result := s.getDB(ctx).Where("org_id = ? and name = ?", orgId, deviceName).First(&device)
	if result.Error != nil {
		s.log.WithError(result.Error).Errorf("Failed to fetch device %s from database", deviceName)
		return strings.Contains(result.Error.Error(), "deadlock"), uuid.Nil, false, store.ErrorFromGormError(result.Error)
	}
	s.log.Infof("Successfully fetched device %s from database", deviceName)

	// Check if device has awaiting reconnect annotation
	annotations := util.EnsureMap(device.Annotations)
	waitingAnnotation, hasWaitingAnnotation := annotations[domain.DeviceAnnotationAwaitingReconnect]
	s.log.Infof("Device %s awaiting reconnect annotation: hasAnnotation=%t, value=%s", deviceName, hasWaitingAnnotation, waitingAnnotation)

	if !hasWaitingAnnotation || waitingAnnotation != "true" {
		s.log.Infof("Device %s does not have awaiting reconnect annotation or value is not 'true', skipping processing", deviceName)
		return false, uuid.Nil, false, nil // No awaiting reconnect annotation, nothing to do
	}

	// Get device-reported version from params (what the device thinks its current version is)
	var deviceVersion int64 = 0
	deviceVersionStr := "0"
	if deviceReportedVersion != nil && *deviceReportedVersion != "" {
		deviceVersion, err = strconv.ParseInt(*deviceReportedVersion, 10, 64)
		if err != nil {
			s.log.Warnf("Failed to parse device reported version '%s' for device %s: %v", *deviceReportedVersion, deviceName, err)
			// Ignore parsing errors, use default value 0
			deviceVersionStr = "0"
		} else {
			s.log.Infof("Successfully parsed device reported version '%s' to %d for device %s", *deviceReportedVersion, deviceVersion, deviceName)
			deviceVersionStr = *deviceReportedVersion
		}
	} else {
		s.log.Infof("No device reported version provided for device %s, using default 0", deviceName)
	}

	// Get service version from annotations
	var serviceVersion int64 = 0
	serviceVersionStr := "not found"
	if serviceVersionStrFromAnnotation, hasServiceVersion := annotations[domain.DeviceAnnotationRenderedVersion]; hasServiceVersion {
		serviceVersionStr = serviceVersionStrFromAnnotation
		serviceVersion, err = strconv.ParseInt(serviceVersionStrFromAnnotation, 10, 64)
		if err != nil {
			s.log.Warnf("Failed to parse service version '%s' for device %s: %v", serviceVersionStrFromAnnotation, deviceName, err)
			// Ignore parsing errors, use default value 0
		} else {
			s.log.Infof("Successfully parsed service version '%s' to %d for device %s", serviceVersionStrFromAnnotation, serviceVersion, deviceName)
		}
	} else {
		s.log.Infof("No service version annotation found for device %s, using default 0", deviceName)
	}

	// Track whether device will be moved to conflict paused state
	willBeConflictPaused := deviceVersion > serviceVersion
	s.log.Infof("Version comparison for device %s: deviceVersion=%d (from '%s'), serviceVersion=%d (from '%s'), willBeConflictPaused=%t",
		deviceName, deviceVersion, deviceVersionStr, serviceVersion, serviceVersionStr, willBeConflictPaused)

	// Generate detailed conflict paused info message
	var infoMessage string
	if willBeConflictPaused {
		deviceVersionDisplay := "unknown"
		if deviceReportedVersion != nil && *deviceReportedVersion != "" {
			deviceVersionDisplay = *deviceReportedVersion
		}
		infoMessage = fmt.Sprintf("Device reconciliation is paused due to a state conflict between the service and the device's agent; manual intervention is required. (device reported version %s > device version known to service %d)", deviceVersionDisplay, serviceVersion)
		s.log.Infof("Device %s will be moved to conflict paused state: %s", deviceName, infoMessage)
	} else {
		infoMessage = "Device is up to date"
		s.log.Infof("Device %s is up to date, will be set to online status", deviceName)
	}

	sql := fmt.Sprintf(`
		UPDATE devices
		SET
			annotations = (annotations - ?::text) || CASE
				WHEN ? THEN jsonb_build_object(?::text, 'true')
				ELSE '{}'::jsonb
			END,
			status = jsonb_set(
				jsonb_set(
					jsonb_set(COALESCE(status, '{}'::jsonb), '{summary}', jsonb_build_object('status', ?::text, 'info', ?::text), true),
					'{updated}', CASE WHEN %s
						THEN COALESCE(status->'updated', '{}'::jsonb) || jsonb_build_object('status', ?::text)
						ELSE jsonb_build_object('status', ?::text)
					END, true
				),
				'{config,renderedVersion}', to_jsonb(?::text), true
			),
			service_conditions = COALESCE(service_conditions, '{}'::jsonb) - 'applicationSummary' - 'applicationSummaryVersion',
			resource_version = COALESCE(resource_version, 0) + 1
		WHERE org_id = ? AND uid = ? AND deleted_at IS NULL
	`, capabilityBlockedSQL)

	var status string
	if willBeConflictPaused {
		status = string(domain.DeviceSummaryStatusConflictPaused)
	} else {
		status = string(domain.DeviceSummaryStatusOnline)
	}

	// Determine updated status based on version comparison
	var updatedStatus string
	if deviceVersion == serviceVersion {
		updatedStatus = string(domain.DeviceUpdatedStatusUpToDate)
	} else {
		updatedStatus = string(domain.DeviceUpdatedStatusOutOfDate)
	}

	// Prepare the device reported version for the update
	deviceReportedVersionStr := "0"
	if deviceReportedVersion != nil && *deviceReportedVersion != "" {
		deviceReportedVersionStr = *deviceReportedVersion
	}

	s.log.Infof("Executing database update for device %s with status=%s, willBeConflictPaused=%t, deviceReportedVersionStr=%s, updatedStatus=%s",
		deviceName, status, willBeConflictPaused, deviceReportedVersionStr, updatedStatus)

	result = s.getDB(ctx).Exec(sql,
		domain.DeviceAnnotationAwaitingReconnect,
		willBeConflictPaused,
		domain.DeviceAnnotationConflictPaused,
		status,
		infoMessage,
		domain.DeviceUpdatedStatusOutOfDate,
		updatedStatus,
		deviceReportedVersionStr,
		orgId,
		device.UID,
	)
	err = store.ErrorFromGormError(result.Error)
	if err != nil {
		s.log.WithError(err).Errorf("Failed to update device %s in database", deviceName)
		return strings.Contains(err.Error(), "deadlock"), uuid.Nil, false, err
	}
	if result.RowsAffected == 0 {
		s.log.Warnf("No rows were updated for device %s - device may have been deleted or modified concurrently", deviceName)
		return true, uuid.Nil, false, flterrors.ErrNoRowsUpdated
	}

	s.log.Infof("Successfully updated device %s in database: rowsAffected=%d, willBeConflictPaused=%t",
		deviceName, result.RowsAffected, willBeConflictPaused)
	return false, device.UID, willBeConflictPaused, nil
}

func (s *DeviceStore) setOutOfDate(ctx context.Context, orgId, fleetUID uuid.UUID) (bool, error) {
	err := s.getDB(ctx).Model(&model.Device{}).Where("org_id = ? AND owner_uid = ? AND (status->'updated'->>'status' = ?)",
		orgId, fleetUID, domain.DeviceUpdatedStatusUpToDate).Updates(map[string]any{
		"status": gorm.Expr(`jsonb_set(jsonb_set(status, '{updated,status}', to_jsonb(?::text)),'{updated,info}', to_jsonb(?::text))`,
			domain.DeviceUpdatedStatusOutOfDate, domain.DeviceOutOfSyncWithFleetText),
		"resource_version": gorm.Expr("resource_version + 1"),
	}).Error
	if err != nil {
		return strings.Contains(err.Error(), "deadlock"), store.ErrorFromGormError(err)
	}
	return false, nil
}

func (s *DeviceStore) SetOutOfDate(ctx context.Context, orgId, fleetUID uuid.UUID) error {
	return store.RetryUpdate(func() (bool, error) {
		return s.setOutOfDate(ctx, orgId, fleetUID)
	})
}

func (s *DeviceStore) GetRendered(ctx context.Context, orgId uuid.UUID, name string, knownRenderedVersion *string, consoleGrpcEndpoint string) (*domain.Device, error) {
	var deviceModel model.Device
	result := s.getDB(ctx).Where("org_id = ? AND name = ?", orgId, name).Take(&deviceModel)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}

	return deviceModel.ToApiResource(model.WithRendered(ctx, knownRenderedVersion))
}

func (s *DeviceStore) GetLastSeen(ctx context.Context, orgId uuid.UUID, name string) (*time.Time, error) {
	var deviceModel model.DeviceTimestamp
	result := s.getDB(ctx).Where("org_id = ? AND name = ?", orgId, name).Take(&deviceModel)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}

	return deviceModel.LastSeen, nil
}

func (s *DeviceStore) OverwriteRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string, repositoryNames ...string) error {
	return s.getDB(ctx).Transaction(func(innerTx *gorm.DB) error {
		var device model.Device
		if err := innerTx.Select("uid", "org_id", "name").Where("org_id = ? AND name = ?", orgId, name).Take(&device).Error; err != nil {
			return store.ErrorFromGormError(err)
		}
		return replaceDeviceRepositoryRefs(innerTx, &device, repositoryNames)
	})
}

// ReplaceRepositoryRefsIfCurrent replaces the repository references of a
// standalone device with exactly the given names, but only while the device
// still has the given generation. It locks the device row and checks the
// generation and owner in the same transaction as the replacement, joining a
// transaction already carried by ctx, so a writer that read an older version
// of the device, or a device that a fleet now owns, leaves the references
// untouched and gets applied=false.
func (s *DeviceStore) ReplaceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, repositoryNames ...string) (bool, error) {
	applied := false
	err := store.RunInTransaction(ctx, s.dbHandler, func(tx *gorm.DB) error {
		var current model.Device
		result := tx.Raw(`SELECT uid, org_id, name, generation, owner FROM devices WHERE org_id = ? AND name = ? AND deleted_at IS NULL FOR UPDATE`, orgId, name).Scan(&current)
		if result.Error != nil {
			return store.ErrorFromGormError(result.Error)
		}
		if result.RowsAffected == 0 {
			return flterrors.ErrResourceNotFound
		}
		if lo.FromPtr(current.Generation) != generation || lo.FromPtr(current.Owner) != "" {
			return nil
		}
		if err := replaceDeviceRepositoryRefs(tx, &current, repositoryNames); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

// replaceDeviceRepositoryRefs makes db's device_repos rows for the device
// match exactly repositoryNames. Names without a Repository yet get a
// placeholder repository row, as references always have.
func replaceDeviceRepositoryRefs(db *gorm.DB, device *model.Device, repositoryNames []string) error {
	if err := store.CreateMissingRepositories(db, device.OrgID, repositoryNames); err != nil {
		return err
	}
	stale := db.Where("device_org_id = ? AND device_uid = ?", device.OrgID, device.UID)
	if len(repositoryNames) > 0 {
		references := lo.Map(lo.Uniq(repositoryNames), func(repositoryName string, _ int) model.DeviceRepository {
			return model.DeviceRepository{RepositoryOrgID: device.OrgID, RepositoryName: repositoryName, DeviceOrgID: device.OrgID, DeviceName: device.Name, DeviceUID: &device.UID}
		})
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&references).Error; err != nil {
			return store.ErrorFromGormError(err)
		}
		stale = stale.Where("repository_name NOT IN ?", repositoryNames)
	}
	return store.ErrorFromGormError(stale.Delete(&model.DeviceRepository{}).Error)
}

func (s *DeviceStore) GetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, error) {
	db := s.getDB(ctx)
	device := db.Model(&model.Device{}).Select("uid").Where("org_id = ? AND name = ?", orgId, name)
	referenced := db.Model(&model.DeviceRepository{}).Select("repository_name").Where("repository_org_id = ? AND device_uid = (?)", orgId, device)
	var repos []model.Repository
	if err := db.Where("org_id = ? AND name IN (?)", orgId, referenced).Find(&repos).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	repositories, err := model.RepositoriesToApiResource(repos, nil, nil)
	if err != nil {
		return nil, err
	}
	return &repositories, nil
}

func (s *DeviceStore) ListDevicesByServiceCondition(ctx context.Context, orgId uuid.UUID, conditionType string, conditionStatus string, listParams store.ListParams) (*domain.DeviceList, error) {
	// Use raw SQL to efficiently query JSONB service_conditions field
	// The service_conditions field is stored as JSONB for optimal performance
	var devices []model.Device
	var nextContinue *string
	var numRemaining *int64

	// Decommissioning devices are outside mapping rollouts and may retain stale conditions until deletion.
	// Build the raw SQL query with proper pagination support for JSONB
	baseSQL := `
		SELECT * FROM devices
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND spec->'decommissioning' IS NULL
			AND service_conditions IS NOT NULL
			AND (service_conditions->'conditions') @>
				jsonb_build_array(jsonb_build_object('type', ?::text, 'status', ?::text))`

	// Handle pagination - add WHERE condition before ORDER BY
	var args []interface{}
	args = append(args, orgId, conditionType, conditionStatus)

	if listParams.Continue != nil && len(listParams.Continue.Names) > 0 {
		baseSQL += " AND name > ?"
		args = append(args, listParams.Continue.Names[0])
	}

	// Add ORDER BY after all WHERE conditions
	baseSQL += " ORDER BY name ASC"

	// Add limit
	baseSQL += " LIMIT ?"
	args = append(args, listParams.Limit)

	// Execute the query
	if err := s.getDB(ctx).Raw(baseSQL, args...).Scan(&devices).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	// Calculate pagination metadata
	if len(devices) > 0 && len(devices) == listParams.Limit {
		// Check if there are more results
		var count int64
		countSQL := `
			SELECT COUNT(*) FROM devices
			WHERE org_id = ?
				AND deleted_at IS NULL
				AND spec->'decommissioning' IS NULL
				AND service_conditions IS NOT NULL
				AND (service_conditions->'conditions') @>
					jsonb_build_array(jsonb_build_object('type', ?::text, 'status', ?::text))
				AND name > ?`

		countArgs := []interface{}{orgId, conditionType, conditionStatus, devices[len(devices)-1].Name}
		if err := s.getDB(ctx).Raw(countSQL, countArgs...).Scan(&count).Error; err != nil {
			return nil, store.ErrorFromGormError(err)
		}

		if count > 0 {
			nextContinue = store.BuildContinueString([]string{devices[len(devices)-1].Name}, count)
			numRemaining = &count
		}
	}

	result, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	return &result, err
}

func (s *DeviceStore) ListDevicesByOsCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error) {
	var devices []model.Device
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM devices
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND spec->'os'->'catalogItemRef'->>'catalog' = ?
			AND spec->'os'->'catalogItemRef'->>'item' = ?`

	args := []interface{}{orgId, catalog, item}

	if listParams.Continue != nil && len(listParams.Continue.Names) > 0 {
		querySQL += " AND name > ?"
		args = append(args, listParams.Continue.Names[0])
	}

	querySQL += " ORDER BY name ASC"

	if listParams.Limit > 0 {
		querySQL += " LIMIT ?"
		args = append(args, listParams.Limit+1)
	}

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&devices).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(devices) > listParams.Limit {
		devices = devices[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{devices[len(devices)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	return &result, err
}

func (s *DeviceStore) ListDevicesByAppCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error) {
	var devices []model.Device
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM devices
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND jsonb_path_query_array(spec, '$.applications[*].catalogItemRef') @> ?::jsonb`

	catalogRef, err := json.Marshal([]map[string]string{{"catalog": catalog, "item": item}})
	if err != nil {
		return nil, err
	}
	args := []interface{}{orgId, string(catalogRef)}

	if listParams.Continue != nil && len(listParams.Continue.Names) > 0 {
		querySQL += " AND name > ?"
		args = append(args, listParams.Continue.Names[0])
	}

	querySQL += " ORDER BY name ASC"

	if listParams.Limit > 0 {
		querySQL += " LIMIT ?"
		args = append(args, listParams.Limit+1)
	}

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&devices).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(devices) > listParams.Limit {
		devices = devices[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{devices[len(devices)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	return &result, err
}

func (s *DeviceStore) ListDevicesByVolumeCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.DeviceList, error) {
	var devices []model.Device
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM devices
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND jsonb_path_query_array(spec, '$.applications[*].volumes[*].image.catalogItemRef') @> ?::jsonb`

	catalogRef, err := json.Marshal([]map[string]string{{"catalog": catalog, "item": item}})
	if err != nil {
		return nil, err
	}
	args := []interface{}{orgId, string(catalogRef)}

	if listParams.Continue != nil && len(listParams.Continue.Names) > 0 {
		querySQL += " AND name > ?"
		args = append(args, listParams.Continue.Names[0])
	}

	querySQL += " ORDER BY name ASC"

	if listParams.Limit > 0 {
		querySQL += " LIMIT ?"
		args = append(args, listParams.Limit+1)
	}

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&devices).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(devices) > listParams.Limit {
		devices = devices[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{devices[len(devices)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.DevicesToApiResource(devices, nextContinue, numRemaining)
	return &result, err
}

// CountByOrgAndStatusResult holds the result of the group by query
// for organization and status.
type CountByOrgAndStatusResult struct {
	OrgID  string
	Status string
	Fleet  string
	Count  int64
}

// CountByOrgAndStatus returns the count of devices grouped by org_id and status.
func (s *DeviceStore) CountByOrgAndStatus(ctx context.Context, orgId *uuid.UUID, statusType DeviceStatusType, groupByFleet bool) ([]CountByOrgAndStatusResult, error) {
	var query *gorm.DB
	var err error

	if orgId != nil {
		query, err = store.ListQuery(&model.Device{}).BuildNoOrder(ctx, s.getDB(ctx), *orgId, store.ListParams{})
	} else {
		// When orgId is nil, we don't filter by org_id
		query = s.getDB(ctx).Model(&model.Device{})
	}

	if err != nil {
		return nil, err
	}

	// Validate the status type
	if err := statusType.Validate(); err != nil {
		return nil, err
	}

	// Determine which status field to use
	var statusField string
	switch statusType {
	case DeviceStatusTypeSummary:
		statusField = "status->'summary'->>'status'"
	case DeviceStatusTypeApplication:
		statusField = "status->'applicationsSummary'->>'status'"
	case DeviceStatusTypeUpdate:
		statusField = "status->'updated'->>'status'"
	default:
		statusField = "status->'summary'->>'status'" // default to summary
	}

	selectList := []string{
		"org_id as org_id",
		statusField + " as status",
		"COUNT(*) as count",
	}

	if groupByFleet {
		selectList = append(selectList, "owner as fleet")
	}
	groupList := []string{"org_id", statusField}
	if groupByFleet {
		groupList = append(groupList, "owner")
	}
	query = query.Select(selectList).Group(strings.Join(groupList, ","))

	var results []CountByOrgAndStatusResult
	err = query.Scan(&results).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return results, nil
}

// RemoveConflictPausedAnnotation removes the conflictPaused annotation from all devices matching the selector
// Returns the count of affected devices and their IDs
func (s *DeviceStore) RemoveConflictPausedAnnotation(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, []domain.ObjectReference, error) {
	var affectedRows int64
	var devices []domain.ObjectReference
	resolver, err := selector.NewCompositeSelectorResolver(&model.Device{})
	if err != nil {
		return 0, nil, fmt.Errorf("create device selector resolver: %w", err)
	}

	err = store.RetryUpdate(func() (bool, error) {
		// Use RETURNING clause to get the names of actually updated devices
		var updatedDevices []model.Device

		query, err := store.ListQuery(&updatedDevices, store.WithSelectorResolver(resolver)).BuildNoOrder(ctx, s.getDB(ctx), orgId, listParams)
		if err != nil {
			return false, err
		}

		// Only update devices that actually have the conflictPaused annotation
		query = query.Where("annotations ? ?", gorm.Expr("?"), domain.DeviceAnnotationConflictPaused)

		result := query.
			Clauses(clause.Returning{}).
			Updates(map[string]any{
				"annotations":      gorm.Expr("annotations - ? - ?", domain.DeviceAnnotationConflictPaused, domain.DeviceAnnotationRenderedSpecHash),
				"resource_version": gorm.Expr("resource_version + 1"),
			})

		affectedRows = result.RowsAffected
		err = store.ErrorFromGormError(result.Error)
		if err != nil {
			return strings.Contains(err.Error(), "deadlock"), err
		}

		devices = make([]domain.ObjectReference, len(updatedDevices))
		for i, device := range updatedDevices {
			devices[i] = domain.ObjectReference{Kind: domain.DeviceKind, Name: device.Name, Uid: model.UIDToAPI(device.UID)}
		}

		return false, nil
	})

	return affectedRows, devices, err
}

func getSortColumns(listParams store.ListParams) ([]store.SortColumn, store.SortOrder, string) {
	order := store.SortAsc
	if listParams.SortOrder != nil {
		order = *listParams.SortOrder
	}
	op := map[store.SortOrder]string{store.SortAsc: ">=", store.SortDesc: "<="}[order]

	columns := listParams.SortColumns
	if len(columns) == 0 {
		columns = []store.SortColumn{store.SortByName}
	}

	return columns, order, op
}
