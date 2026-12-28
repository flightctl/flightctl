package fleet

import (
	"context"
	b64 "encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FleetMutation is the unit apply mutates. Handlers decide all field changes.
// Fleet is nil on the create path until apply assigns it.
type FleetMutation struct {
	Fleet *domain.Fleet
}

func (m *FleetMutation) Resource() *domain.Fleet { return m.Fleet }

func (m *FleetMutation) SetResource(fleet *domain.Fleet) { m.Fleet = fleet }

func (m *FleetMutation) Clone() (store.ResourceMutation[domain.Fleet], error) {
	out := &FleetMutation{}
	if m.Fleet != nil {
		cloned, err := store.CloneJSON(m.Fleet)
		if err != nil {
			return nil, err
		}
		out.Fleet = cloned
	}
	return out, nil
}

// RequireExisting returns ErrResourceNotFound when Fleet is nil (create path).
// Update-only callers should invoke this at the start of apply.
func (m *FleetMutation) RequireExisting() error {
	if m.Fleet == nil {
		return flterrors.ErrResourceNotFound
	}
	return nil
}

// FleetApplyFunc mutates m in place on every Mutate attempt.
type FleetApplyFunc func(m *FleetMutation) error

var _ store.ResourceMutation[domain.Fleet] = (*FleetMutation)(nil)

type Store interface {
	InitialMigration(ctx context.Context) error

	// Create inserts a fleet. Duplicate names return ErrDuplicateName.
	// No events; the caller fires its own callback.
	Create(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) (*domain.Fleet, error)
	// Mutate loads (or uses previous once), runs apply, and persists via Create / Update.
	// If the fleet does not exist, m.Fleet is nil and apply must assign it (create);
	// otherwise apply mutates a clone. Returns created and the pre-mutation snapshot so
	// the caller can fire its own event callback; Mutate itself never calls one.
	// Create-only API callers should use Create instead. Update-only callers should call
	// m.RequireExisting() in apply.
	Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.Fleet, apply FleetApplyFunc) (updated *domain.Fleet, before *domain.Fleet, created bool, err error)
	// UpdateStatus sets fleet.Status via Mutate. No events; the caller fires its own callback.
	UpdateStatus(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) (updated *domain.Fleet, before *domain.Fleet, err error)
	// UpdateAnnotations merges annotations (and applies deleteKeys) via Mutate.
	// No events; the caller fires its own callback using before/updated.
	UpdateAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string) (updated *domain.Fleet, before *domain.Fleet, err error)
	Get(ctx context.Context, orgId uuid.UUID, name string, opts ...GetOption) (*domain.Fleet, error)
	List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, opts ...ListOption) (*domain.FleetList, error)
	Delete(ctx context.Context, orgId uuid.UUID, name string, eventCallback store.EventCallback) error

	ListRolloutDeviceSelection(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, error)
	ListDisruptionBudgetFleets(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, error)
	UnsetOwner(ctx context.Context, tx *gorm.DB, orgId, ownerUID uuid.UUID) error
	UnsetOwnerByKind(ctx context.Context, tx *gorm.DB, orgId uuid.UUID, resourceKind string) error
	OverwriteRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string, repositoryNames ...string) error
	ReplaceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, repositoryNames ...string) (bool, error)
	GetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, error)

	// GuardOsImage atomically locks a fleet row, calls mutate under the lock
	// to decide whether and how to transform the OS image, and persists the
	// narrow change. mutate receives the current fleet read under the row
	// lock and returns the new OS image string and whether a write should
	// occur. When write is false or the image is unchanged, no mutation is
	// persisted and the returned before/after are nil.
	GuardOsImage(ctx context.Context, orgId uuid.UUID, name string,
		mutate func(fleet *domain.Fleet) (newImage string, write bool),
	) (before *domain.Fleet, after *domain.Fleet, applied bool, err error)

	// Used by catalog
	ListFleetsByOsCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error)
	ListFleetsByAppCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error)
	ListFleetsByVolumeCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error)

	// Used by domain metrics
	CountByRolloutStatus(ctx context.Context, orgId *uuid.UUID, _ *string) ([]CountByRolloutStatusResult, error)
}

type FleetStore struct {
	dbHandler    *gorm.DB
	log          logrus.FieldLogger
	genericStore *store.GenericStore[*model.Fleet, model.Fleet, domain.Fleet, domain.FleetList]
}

// Make sure we conform to the Store interface
var _ Store = (*FleetStore)(nil)

func NewFleetStore(db *gorm.DB, log logrus.FieldLogger) *FleetStore {
	genericStore := store.NewGenericStore[*model.Fleet, model.Fleet, domain.Fleet, domain.FleetList](
		db,
		log,
		model.NewFleetFromApiResource,
		(*model.Fleet).ToApiResource,
		model.FleetsToApiResource,
	)
	return &FleetStore{dbHandler: db, log: log, genericStore: genericStore}
}

// ResumeDeltaIfCurrent clears the fleet's delta-preparing state and makes the
// prepared template version current only while the Fleet spec generation still
// matches validation and its source resource marker is not newer than the
// prepare. The preparing condition prevents a redelivered completion event
// from claiming the same resource twice.
func (s *FleetStore) ResumeDeltaIfCurrent(ctx context.Context, orgID uuid.UUID, name string, uid *uuid.UUID, templateVersion string, sourceResourceVersion int64) (*domain.Fleet, error) {
	var fleet model.Fleet
	result := s.getDB(ctx).Raw(`
		UPDATE fleets
		SET status = (
				jsonb_set(
					COALESCE(status, '{}'::jsonb),
					'{conditions}',
					COALESCE((
						SELECT jsonb_agg(condition_json ORDER BY ordinal)
						FROM jsonb_array_elements(COALESCE(status->'conditions', '[]'::jsonb))
							WITH ORDINALITY AS condition_rows(condition_json, ordinal)
						WHERE condition_json->>'type' <> @condition_type
					), '[]'::jsonb),
					true
				)
				- 'deltaGeneration'
			),
			resource_version = resource_version + 1,
			annotations = (
				COALESCE(annotations, '{}'::jsonb)
				|| jsonb_build_object(CAST(@template_version_annotation AS text), CAST(@template_version AS text))
			) - @source_resource_version_annotation - @source_generation_annotation
		WHERE org_id = @org_id
		  AND name = @name
		  AND uid = COALESCE(CAST(@uid AS uuid), uid)
		  AND deleted_at IS NULL
		  AND CASE
				WHEN annotations->>@source_resource_version_annotation ~ '^[0-9]+$'
				THEN (annotations->>@source_resource_version_annotation)::numeric <= @source_resource_version
				ELSE FALSE
		  END
		  AND CASE
				WHEN annotations->>@source_generation_annotation ~ '^[0-9]+$'
				THEN (annotations->>@source_generation_annotation)::numeric = generation
				ELSE FALSE
			  END
		  AND EXISTS (
				SELECT 1
				FROM jsonb_array_elements(COALESCE(status->'conditions', '[]'::jsonb)) AS condition_rows(condition_json)
				WHERE condition_json->>'type' = @condition_type
		  )
		RETURNING *
	`, map[string]interface{}{
		"org_id":                             orgID,
		"name":                               name,
		"uid":                                uid,
		"template_version":                   templateVersion,
		"template_version_annotation":        domain.FleetAnnotationTemplateVersion,
		"source_resource_version":            fmt.Sprintf("%d", sourceResourceVersion),
		"source_resource_version_annotation": domain.FleetAnnotationDeltaPrepareResourceVersion,
		"source_generation_annotation":       domain.FleetAnnotationDeltaPrepareGeneration,
		"condition_type":                     string(domain.ConditionTypeFleetDeltaPreparing),
	}).Scan(&fleet)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	updated, err := fleet.ToApiResource()
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *FleetStore) callEventCallback(ctx context.Context, eventCallback store.EventCallback, orgId uuid.UUID, name string, oldFleet, newFleet *domain.Fleet, created bool, err error) {
	if eventCallback == nil {
		return
	}

	store.SafeEventCallback(s.log, func() {
		eventCallback(ctx, domain.FleetKind, orgId, name, oldFleet, newFleet, created, err)
	})
}
func (s *FleetStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *FleetStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)

	if err := db.AutoMigrate(&model.Fleet{}); err != nil {
		return err
	}
	if err := schema.IdentifyByUID(db, "fleets", "uid", "idx_fleets_org_name"); err != nil {
		return err
	}
	if err := db.AutoMigrate(&model.FleetRepository{}); err != nil {
		return err
	}

	// Create GIN index for Fleet labels
	if !db.Migrator().HasIndex(&model.Fleet{}, "idx_fleet_labels") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_fleet_labels ON fleets USING GIN (labels)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.Fleet{}, "Labels"); err != nil {
				return err
			}
		}
	}

	// Create GIN index for Fleet annotations
	if !db.Migrator().HasIndex(&model.Fleet{}, "idx_fleet_annotations") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_fleet_annotations ON fleets USING GIN (annotations)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.Fleet{}, "Annotations"); err != nil {
				return err
			}
		}
	}

	if err := s.createFleetOsCatalogRefIndex(db); err != nil {
		return err
	}

	if err := s.createFleetAppCatalogRefIndex(db); err != nil {
		return err
	}

	if err := s.createFleetVolumeCatalogRefIndex(db); err != nil {
		return err
	}

	return nil
}

func (s *FleetStore) createFleetOsCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_fleets_os_catalog_ref
		ON fleets ((spec->'template'->'spec'->'os'->'catalogItemRef'->>'catalog'), (spec->'template'->'spec'->'os'->'catalogItemRef'->>'item'))
		WHERE deleted_at IS NULL`).Error
}

func (s *FleetStore) createFleetAppCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_fleets_app_catalog_refs
		ON fleets USING GIN ((jsonb_path_query_array(spec, '$.template.spec.applications[*].catalogItemRef')) jsonb_path_ops)
		WHERE deleted_at IS NULL`).Error
}

func (s *FleetStore) createFleetVolumeCatalogRefIndex(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`CREATE INDEX IF NOT EXISTS idx_fleets_volume_catalog_refs
		ON fleets USING GIN ((jsonb_path_query_array(spec, '$.template.spec.applications[*].volumes[*].image.catalogItemRef')) jsonb_path_ops)
		WHERE deleted_at IS NULL`).Error
}

// Mutate loads the named fleet (or uses previous on the first attempt), runs apply,
// and persists via GenericStore.Mutate using Create / Update.
// Missing fleets are created (apply must set Fleet); existing ones are updated.
// The caller is responsible for firing any event callback using the returned
// before/updated/created values.
func (s *FleetStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.Fleet, apply FleetApplyFunc) (*domain.Fleet, *domain.Fleet, bool, error) {
	if previous != nil && lo.FromPtr(previous.Metadata.Name) != name {
		previous = nil
	}
	return s.genericStore.Mutate(ctx, orgId, name, previous, store.MutateHooks[domain.Fleet]{
		Wrap: func(fleet *domain.Fleet) store.ResourceMutation[domain.Fleet] {
			return &FleetMutation{Fleet: fleet}
		},
		PersistCreate: func(ctx context.Context, orgId uuid.UUID, m store.ResourceMutation[domain.Fleet]) (*domain.Fleet, error) {
			return s.Create(ctx, orgId, m.Resource())
		},
		PersistUpdate: func(ctx context.Context, orgId uuid.UUID, _ string, before *domain.Fleet, m store.ResourceMutation[domain.Fleet]) (bool, error) {
			return s.Update(ctx, orgId, before, m.Resource())
		},
	}, func(m store.ResourceMutation[domain.Fleet]) error {
		return apply(m.(*FleetMutation))
	})
}

// UpdateStatus sets fleet.Status via Mutate.
func (s *FleetStore) UpdateStatus(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) (*domain.Fleet, *domain.Fleet, error) {
	if fleet == nil {
		return nil, nil, flterrors.ErrResourceIsNil
	}
	name := lo.FromPtr(fleet.Metadata.Name)
	updated, before, _, err := s.Mutate(ctx, orgId, name, nil, func(m *FleetMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		m.Fleet.Status = fleet.Status
		return nil
	})
	return updated, before, err
}

// UpdateAnnotations merges annotations via Mutate.
func (s *FleetStore) UpdateAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string) (*domain.Fleet, *domain.Fleet, error) {
	updated, before, _, err := s.Mutate(ctx, orgId, name, nil, func(m *FleetMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		merged := store.MergeAnnotations(m.Fleet.Metadata.Annotations, annotations, deleteKeys)
		m.Fleet.Metadata.Annotations = &merged
		return nil
	})
	return updated, before, err
}

// Create inserts a fleet. No events; callers fire their own callbacks.
func (s *FleetStore) Create(ctx context.Context, orgId uuid.UUID, fleet *domain.Fleet) (*domain.Fleet, error) {
	if fleet == nil {
		return nil, flterrors.ErrResourceIsNil
	}
	fleetModel, err := model.NewFleetFromApiResource(fleet)
	if err != nil {
		return nil, err
	}
	fleetModel.OrgID = orgId
	fleetModel.Generation = lo.ToPtr(int64(1))
	fleetModel.ResourceVersion = lo.ToPtr(int64(1))

	result := s.getDB(ctx).Create(fleetModel)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return fleetModel.ToApiResource()
}

// Update writes a fleet update. Returns retry=true on lost optimistic lock / deadlock.
func (s *FleetStore) Update(ctx context.Context, orgId uuid.UUID, before, fleet *domain.Fleet) (bool, error) {
	existing, err := model.NewFleetFromApiResource(before)
	if err != nil {
		return false, err
	}
	uid, err := model.UIDFromAPI(before.Metadata.Uid)
	if err != nil {
		return false, err
	}

	fromAPI, err := model.NewFleetFromApiResource(fleet)
	if err != nil {
		return false, err
	}

	// Prefer API-level Spec comparison so generation tracks the same Spec delta
	// that event emission uses (HasSameSpecAs alone can miss union/ref changes
	// if model conversion ever loses fields).
	generation := lo.FromPtr(existing.Generation)
	apiSpecChanged := before != nil && fleet != nil &&
		!domain.FleetSpecsAreEqual(before.Spec, fleet.Spec)
	if apiSpecChanged || !fromAPI.HasSameSpecAs(existing) {
		generation++
	}

	updates := map[string]interface{}{
		"spec":             fromAPI.Spec,
		"labels":           model.MakeJSONMap(fromAPI.Labels),
		"annotations":      model.MakeJSONMap(fromAPI.Annotations),
		"owner":            fromAPI.Owner,
		"owner_uid":        fromAPI.OwnerUID,
		"generation":       generation,
		"status":           fromAPI.Status,
		"resource_version": gorm.Expr("resource_version + 1"),
	}

	result := store.WhereObject(s.getDB(ctx).Model(&model.Fleet{}), orgId, uid, existing.Name).
		Where("resource_version = ?", lo.FromPtr(existing.ResourceVersion)).Updates(updates)
	if result.Error != nil {
		err := store.ErrorFromGormError(result.Error)
		return strings.Contains(err.Error(), "deadlock"), err
	}
	if result.RowsAffected == 0 {
		return true, flterrors.ErrNoRowsUpdated
	}

	fleet.Metadata.Generation = lo.ToPtr(generation)
	fleet.Metadata.ResourceVersion = lo.ToPtr(strconv.FormatInt(lo.FromPtr(existing.ResourceVersion)+1, 10))
	return false, nil
}

type GetOption func(*getOptions)

type getOptions struct {
	withDeviceSummary bool
}

func GetWithDeviceSummary(val bool) GetOption {
	return func(o *getOptions) {
		o.withDeviceSummary = val
	}
}

func (s *FleetStore) Get(ctx context.Context, orgId uuid.UUID, name string, opts ...GetOption) (*domain.Fleet, error) {
	options := getOptions{}
	for _, opt := range opts {
		opt(&options)
	}

	var fleet fleetWithCount

	result := s.getDB(ctx).Table("fleets").Where("org_id = ? and name = ?", orgId, name).
		Select(fleetSelectStr(options.withDeviceSummary)).
		Scan(&fleet)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	} else if result.RowsAffected == 0 {
		return nil, flterrors.ErrResourceNotFound
	}

	var summary *domain.DevicesSummary // Remains nil unless withDeviceSummary is true; will be omitted in JSON if not set

	if options.withDeviceSummary {
		summary = &domain.DevicesSummary{Total: fleet.DeviceCount}
		err := s.addStatusSummary(ctx, orgId, fleet.UID, summary)
		if err != nil {
			return nil, err
		}
	}

	// Passing summary (nil if not set), handled downstream
	apiFleet, _ := fleet.ToApiResource(model.WithDevicesSummary(summary))
	return apiFleet, nil
}

func (s *FleetStore) addStatusSummary(ctx context.Context, orgId, fleetUID uuid.UUID, summary *domain.DevicesSummary) error {
	fs, err := selector.NewFieldSelectorFromMap(
		map[string]string{"metadata.ownerUid": fleetUID.String()})
	if err != nil {
		return err
	}
	deviceQuery, err := store.ListQuery(&model.Device{}).Build(ctx, s.getDB(ctx), orgId, store.ListParams{FieldSelector: fs})
	if err != nil {
		return err
	}

	statusCount, err := store.CountStatusList(ctx, deviceQuery,
		"status.applicationsSummary.status",
		"status.summary.status",
		"status.updated.status",
		store.OsModeStatusSelector)
	if err != nil {
		return store.ErrorFromGormError(err)
	}

	applicationStatus := statusCount.List("status.applicationsSummary.status")
	summary.ApplicationStatus = applicationStatus

	summaryStatus := statusCount.List("status.summary.status")
	summary.SummaryStatus = summaryStatus

	updateStatus := statusCount.List("status.updated.status")
	summary.UpdateStatus = updateStatus

	osModeStatus := statusCount.List(store.OsModeStatusSelector)
	summary.Capabilities = model.NewDevicesSummaryCapabilities(osModeStatus)

	return nil
}

type ListOption func(*listOptions)

type listOptions struct {
	withDeviceSummary bool
}

func ListWithDevicesSummary(val bool) ListOption {
	return func(o *listOptions) {
		o.withDeviceSummary = val
	}
}

type fleetWithCount struct {
	model.Fleet
	DeviceCount int64
}

func fleetSelectStr(withDeviceSummary bool) string {
	return lo.Ternary(withDeviceSummary,
		"*, (select count(*) from devices where org_id = fleets.org_id and owner_uid = fleets.uid) as device_count",
		"*")
}

// ListRolloutDeviceSelection attempts to get all relevant fleets for rollout device selection.
// A relevant fleet contains at least 1 device that at least one of the conditions below is true:
// - marked as selected for rollout
// - the template version of the fleet is not the same the template version in the annotation 'device-controller/renderedTemplateVersion'
// - the field 'status.config.renderedVersion' is not the same as the annotation 'device-controller/renderedVersion'
func (s *FleetStore) ListRolloutDeviceSelection(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, error) {
	var fleets []model.Fleet
	err := s.getDB(ctx).Raw(fmt.Sprintf(`select * from (select *, annotations ->> '%s' as tv from fleets) as main_query
         where
             org_id = ? and
             deleted_at is null and
             exists
                 (select 1 from devices d where
                           deleted_at is null and
                           (annotations ? '%s' or
                                 main_query.tv <> COALESCE(annotations ->> '%s', '') or
                           		 status -> 'config' ->> 'renderedVersion' <> COALESCE(annotations ->> '%s', '')) and
                           		 org_id = ? and owner_uid = main_query.uid limit 1)`,
		domain.FleetAnnotationTemplateVersion, domain.DeviceAnnotationSelectedForRollout, domain.DeviceAnnotationRenderedTemplateVersion, domain.DeviceAnnotationRenderedVersion), orgId, gorm.Expr("?"), orgId).Scan(&fleets).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	apiFleets, err := model.FleetsToApiResource(fleets, nil, nil)
	if err != nil {
		return nil, err
	}
	return &apiFleets, nil
}

// ListDisruptionBudgetFleets attempts to get fleets for disruption budget.  Since the disruption budget acts like
// a gate to device rendering, the query searches for fleets that each contains at least 1 device that has different value set
// between tha annotation 'device-controller/templateVersion' which is set before rollout and 'device-controller/renderedTemplateVersion'
// which is set after rollout.
func (s *FleetStore) ListDisruptionBudgetFleets(ctx context.Context, orgId uuid.UUID) (*domain.FleetList, error) {
	var fleets []model.Fleet
	err := s.getDB(ctx).Raw(fmt.Sprintf(`select * from (select *, annotations ->> '%s' as tv from fleets) as main_query
         where
             org_id = ? and
             deleted_at is null and
             exists
                 (select 1 from devices where deleted_at is null and org_id = ? and owner_uid = main_query.uid and
					main_query.tv = annotations ->> '%s' and
                    main_query.tv <> COALESCE(annotations ->> '%s', '') limit 1)`,
		domain.FleetAnnotationTemplateVersion, domain.DeviceAnnotationTemplateVersion, domain.DeviceAnnotationRenderedTemplateVersion), orgId, orgId).Scan(&fleets).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	apiFleets, err := model.FleetsToApiResource(fleets, nil, nil)
	if err != nil {
		return nil, err
	}
	return &apiFleets, nil
}

func (s *FleetStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, opts ...ListOption) (*domain.FleetList, error) {
	var fleetsWithCount []fleetWithCount
	var nextContinue *string
	var numRemaining *int64
	var options listOptions

	lo.ForEach(opts, func(opt ListOption, _ int) { opt(&options) })
	query, err := store.ListQuery(&model.Fleet{}).Build(ctx, s.getDB(ctx), orgId, listParams)
	if err != nil {
		return nil, err
	}
	query = query.Select(fleetSelectStr(options.withDeviceSummary))

	if listParams.Limit > 0 {
		// Request 1 more than the user asked for to see if we need to return "continue"
		query = store.AddPaginationToQuery(query, listParams.Limit+1, listParams.Continue, listParams)
	}
	result := query.Scan(&fleetsWithCount)

	// If we got more than the user requested, remove one record and calculate "continue"
	if listParams.Limit > 0 && len(fleetsWithCount) > listParams.Limit {
		nextContinueStruct := store.Continue{
			Names:   []string{fleetsWithCount[len(fleetsWithCount)-1].Name},
			Version: store.CurrentContinueVersion,
		}
		fleetsWithCount = fleetsWithCount[:len(fleetsWithCount)-1]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			countQuery, err := store.ListQuery(&model.Fleet{}).Build(ctx, s.getDB(ctx), orgId, listParams)
			if err != nil {
				return nil, err
			}
			numRemainingVal = store.CountRemainingItems(countQuery, nextContinueStruct.Names, listParams)
		}
		nextContinueStruct.Count = numRemainingVal
		contByte, _ := json.Marshal(nextContinueStruct)
		contStr := b64.StdEncoding.EncodeToString(contByte)
		nextContinue = &contStr
		numRemaining = &numRemainingVal
	}

	fleets := []model.Fleet{}
	for _, f := range fleetsWithCount {
		if options.withDeviceSummary {
			if f.Fleet.Status.Data.DevicesSummary == nil {
				f.Fleet.Status.Data.DevicesSummary = &domain.DevicesSummary{}
			}
			f.Fleet.Status.Data.DevicesSummary.Total = f.DeviceCount
			err = s.addStatusSummary(ctx, orgId, f.Fleet.UID, f.Fleet.Status.Data.DevicesSummary)
			if err != nil {
				return nil, err
			}
		}
		fleets = append(fleets, f.Fleet)
	}

	apiFleetList, _ := model.FleetsToApiResource(fleets, nextContinue, numRemaining)
	return &apiFleetList, store.ErrorFromGormError(result.Error)
}

func (s *FleetStore) ListIgnoreOrg(ctx context.Context) ([]model.Fleet, error) {
	var fleets []model.Fleet

	result := s.getDB(ctx).Model(&fleets).Find(&fleets)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	return fleets, nil
}

func (s *FleetStore) Delete(ctx context.Context, orgId uuid.UUID, name string, eventCallback store.EventCallback) error {
	uid, err := s.genericStore.DeleteReturningUID(ctx, orgId, name)
	if err == nil && uid != uuid.Nil && eventCallback != nil {
		deleted := &domain.Fleet{Metadata: domain.ObjectMeta{Name: &name, Uid: model.UIDToAPI(uid)}}
		s.callEventCallback(ctx, eventCallback, orgId, name, deleted, nil, false, nil)
	}
	return err
}
func (s *FleetStore) UnsetOwner(ctx context.Context, tx *gorm.DB, orgId, ownerUID uuid.UUID) error {
	db := s.getDB(ctx)
	if tx != nil {
		db = tx
	}
	result := db.Model(&model.Fleet{}).Where("org_id = ? AND owner_uid = ?", orgId, ownerUID).Updates(map[string]interface{}{
		"owner":            nil,
		"owner_uid":        nil,
		"resource_version": gorm.Expr("resource_version + 1"),
	})
	return store.ErrorFromGormError(result.Error)
}

func (s *FleetStore) UnsetOwnerByKind(ctx context.Context, tx *gorm.DB, orgId uuid.UUID, resourceKind string) error {
	db := s.getDB(ctx)
	if tx != nil {
		db = tx
	}
	result := db.Model(&model.Fleet{}).Where("org_id = ? AND owner LIKE ?", orgId, "%"+resourceKind+"/%").Updates(map[string]interface{}{
		"owner":            nil,
		"owner_uid":        nil,
		"resource_version": gorm.Expr("resource_version + 1"),
	})
	return store.ErrorFromGormError(result.Error)
}

func (s *FleetStore) OverwriteRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string, repositoryNames ...string) error {
	return s.getDB(ctx).Transaction(func(innerTx *gorm.DB) error {
		var fleet model.Fleet
		if err := innerTx.Select("uid", "org_id", "name").Where("org_id = ? AND name = ?", orgId, name).Take(&fleet).Error; err != nil {
			return store.ErrorFromGormError(err)
		}
		return replaceFleetRepositoryRefs(innerTx, &fleet, repositoryNames)
	})
}

// ReplaceRepositoryRefsIfCurrent replaces the repository references of a
// fleet with exactly the given names, but only while the fleet still has the
// given generation. It locks the fleet row and checks the generation in the
// same transaction as the replacement, joining a transaction already carried
// by ctx, so a writer that read an older version of the fleet leaves the
// references untouched and gets applied=false.
func (s *FleetStore) ReplaceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, repositoryNames ...string) (bool, error) {
	applied := false
	err := store.RunInTransaction(ctx, s.dbHandler, func(tx *gorm.DB) error {
		var current model.Fleet
		result := tx.Raw(`SELECT uid, org_id, name, generation FROM fleets WHERE org_id = ? AND name = ? AND deleted_at IS NULL FOR UPDATE`, orgId, name).Scan(&current)
		if result.Error != nil {
			return store.ErrorFromGormError(result.Error)
		}
		if result.RowsAffected == 0 {
			return flterrors.ErrResourceNotFound
		}
		if lo.FromPtr(current.Generation) != generation {
			return nil
		}
		if err := replaceFleetRepositoryRefs(tx, &current, repositoryNames); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

// GuardOsImage atomically locks a fleet row, calls mutate under the row lock
// to decide whether and how to transform the OS image, and persists the narrow
// change. The write path only touches spec and generation (resource_version is
// always incremented), leaving labels, annotations, owner, and status
// untouched. It follows the same transaction-scoped row-lock pattern as
// ReplaceRepositoryRefsIfCurrent.
func (s *FleetStore) GuardOsImage(ctx context.Context, orgId uuid.UUID, name string,
	mutate func(fleet *domain.Fleet) (newImage string, write bool),
) (before *domain.Fleet, after *domain.Fleet, applied bool, err error) {
	err = store.RunInTransaction(ctx, s.dbHandler, func(tx *gorm.DB) error {
		// Lock the fleet row for the duration of this transaction.
		var current model.Fleet
		result := tx.Raw(
			`SELECT * FROM fleets WHERE org_id = ? AND name = ? AND deleted_at IS NULL FOR UPDATE`,
			orgId, name,
		).Scan(&current)
		if result.Error != nil {
			return store.ErrorFromGormError(result.Error)
		}
		if result.RowsAffected == 0 {
			return flterrors.ErrResourceNotFound
		}

		// Convert the locked row to the API resource.
		fleet, convErr := current.ToApiResource()
		if convErr != nil {
			return convErr
		}

		// Give the callback a deep clone so it cannot modify the fleet
		// that persistence derives from. The callback's only output is
		// (newImage, write); everything else comes from the untouched
		// locked row.
		callbackView, cloneErr := store.CloneJSON(fleet)
		if cloneErr != nil {
			return cloneErr
		}

		// Let the caller derive the new image from the locked state.
		newImage, write := mutate(callbackView)
		if !write {
			return nil // no-op; before/after stay nil
		}

		// Verify the fleet has an OS spec to mutate.
		if fleet.Spec.Template.Spec.Os == nil {
			return nil
		}
		if newImage == fleet.Spec.Template.Spec.Os.Image {
			return nil // image unchanged — skip write
		}

		// Validate the derived image against the same fleet-template
		// OS-image constraints that ReplaceFleet enforces, so an
		// over-long guarded string cannot bypass the length limit.
		if errs := validateFleetOsImage(newImage); len(errs) > 0 {
			return fmt.Errorf("invalid guarded OS image: %w", errors.Join(errs...))
		}

		// Build the new spec by changing only the OS image in the
		// untouched locked row's spec — never from the callback's view.
		newSpec := fleet.Spec
		osSpec := *fleet.Spec.Template.Spec.Os
		osSpec.Image = newImage
		newSpec.Template.Spec.Os = &osSpec

		// Generation always increments because the spec changed.
		generation := lo.FromPtr(current.Generation) + 1

		// Convert the new spec to its model representation for persistence.
		specHolder, specErr := model.NewFleetFromApiResource(&domain.Fleet{
			Metadata: fleet.Metadata,
			Spec:     newSpec,
		})
		if specErr != nil {
			return specErr
		}

		// Persist within the locked transaction. Use explicit WHERE
		// for org_id, uid and resource_version instead of relying on
		// GORM's primary-key extraction from the model struct, which
		// silently drops zero-valued fields from the clause.
		updates := map[string]interface{}{
			"spec":             specHolder.Spec,
			"generation":       generation,
			"resource_version": gorm.Expr("resource_version + 1"),
		}
		writeResult := tx.Model(&model.Fleet{}).
			Where("org_id = ? AND uid = ? AND resource_version = ?",
				orgId, current.UID, lo.FromPtr(current.ResourceVersion)).
			Updates(updates)
		if writeResult.Error != nil {
			return store.ErrorFromGormError(writeResult.Error)
		}
		if writeResult.RowsAffected == 0 {
			// Should not happen within a FOR UPDATE transaction.
			return flterrors.ErrNoRowsUpdated
		}

		// Build the before snapshot from the untouched locked row.
		beforeSnap, snapErr := store.CloneJSON(fleet)
		if snapErr != nil {
			return snapErr
		}
		before = beforeSnap
		afterFleet := *fleet
		afterFleet.Spec = newSpec
		afterFleet.Metadata.Generation = lo.ToPtr(generation)
		afterFleet.Metadata.ResourceVersion = lo.ToPtr(strconv.FormatInt(lo.FromPtr(current.ResourceVersion)+1, 10))
		after = &afterFleet
		applied = true
		return nil
	})
	return before, after, applied, err
}

// validateFleetOsImage runs the canonical fleet-template OS-image validation
// (conditional guard, OCI grammar, template parameters, length) on the
// derived image, preventing persistence of a value that the normal fleet
// replacement API would reject.
func validateFleetOsImage(image string) []error {
	return domain.ValidateFleetTemplateOsImage(&image, "spec.template.spec.os.image")
}

// replaceFleetRepositoryRefs makes db's fleet_repos rows for the fleet match
// exactly repositoryNames. Names without a Repository yet get a placeholder
// repository row, as references always have.
func replaceFleetRepositoryRefs(db *gorm.DB, fleet *model.Fleet, repositoryNames []string) error {
	if err := store.CreateMissingRepositories(db, fleet.OrgID, repositoryNames); err != nil {
		return err
	}
	stale := db.Where("fleet_org_id = ? AND fleet_uid = ?", fleet.OrgID, fleet.UID)
	if len(repositoryNames) > 0 {
		references := lo.Map(lo.Uniq(repositoryNames), func(repositoryName string, _ int) model.FleetRepository {
			return model.FleetRepository{RepositoryOrgID: fleet.OrgID, RepositoryName: repositoryName, FleetOrgID: fleet.OrgID, FleetName: fleet.Name, FleetUID: &fleet.UID}
		})
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&references).Error; err != nil {
			return store.ErrorFromGormError(err)
		}
		stale = stale.Where("repository_name NOT IN ?", repositoryNames)
	}
	return store.ErrorFromGormError(stale.Delete(&model.FleetRepository{}).Error)
}

func (s *FleetStore) GetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, error) {
	db := s.getDB(ctx)
	fleet := db.Model(&model.Fleet{}).Select("uid").Where("org_id = ? AND name = ?", orgId, name)
	referenced := db.Model(&model.FleetRepository{}).Select("repository_name").Where("repository_org_id = ? AND fleet_uid = (?)", orgId, fleet)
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

func (s *FleetStore) ListFleetsByOsCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error) {
	var fleets []model.Fleet
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM fleets
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND spec->'template'->'spec'->'os'->'catalogItemRef'->>'catalog' = ?
			AND spec->'template'->'spec'->'os'->'catalogItemRef'->>'item' = ?`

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

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&fleets).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(fleets) > listParams.Limit {
		fleets = fleets[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{fleets[len(fleets)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.FleetsToApiResource(fleets, nextContinue, numRemaining)
	return &result, err
}

func (s *FleetStore) ListFleetsByAppCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error) {
	var fleets []model.Fleet
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM fleets
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND jsonb_path_query_array(spec, '$.template.spec.applications[*].catalogItemRef') @> ?::jsonb`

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

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&fleets).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(fleets) > listParams.Limit {
		fleets = fleets[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{fleets[len(fleets)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.FleetsToApiResource(fleets, nextContinue, numRemaining)
	return &result, err
}

func (s *FleetStore) ListFleetsByVolumeCatalogItemRef(ctx context.Context, orgId uuid.UUID, catalog string, item string, listParams store.ListParams) (*domain.FleetList, error) {
	var fleets []model.Fleet
	var nextContinue *string
	var numRemaining *int64

	querySQL := `
		SELECT * FROM fleets
		WHERE org_id = ?
			AND deleted_at IS NULL
			AND jsonb_path_query_array(spec, '$.template.spec.applications[*].volumes[*].image.catalogItemRef') @> ?::jsonb`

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

	if err := s.getDB(ctx).Raw(querySQL, args...).Scan(&fleets).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}

	if listParams.Limit > 0 && len(fleets) > listParams.Limit {
		fleets = fleets[:listParams.Limit]

		var numRemainingVal int64
		if listParams.Continue != nil {
			numRemainingVal = listParams.Continue.Count - int64(listParams.Limit)
			if numRemainingVal < 1 {
				numRemainingVal = 1
			}
		} else {
			numRemainingVal = 1
		}

		nextContinue = store.BuildContinueString([]string{fleets[len(fleets)-1].Name}, numRemainingVal)
		numRemaining = &numRemainingVal
	}

	result, err := model.FleetsToApiResource(fleets, nextContinue, numRemaining)
	return &result, err
}

// CountByRolloutStatusResult holds the result of the group by query
// for fleet rollout status.
type CountByRolloutStatusResult struct {
	OrgID  string
	Status string
	Count  int64
}

// CountByRolloutStatus returns the count of fleets grouped by org_id and rollout status.
func (s *FleetStore) CountByRolloutStatus(ctx context.Context, orgId *uuid.UUID, _ *string) ([]CountByRolloutStatusResult, error) {
	var query *gorm.DB
	var err error

	if orgId != nil {
		query, err = store.ListQuery(&model.Fleet{}).BuildNoOrder(ctx, s.getDB(ctx), *orgId, store.ListParams{})
	} else {
		// When orgId is nil, we don't filter by org_id
		query = s.getDB(ctx).Model(&model.Fleet{})
	}

	if err != nil {
		return nil, err
	}

	// Extract the reason from RolloutInProgress condition
	// The status JSON structure: {"conditions": [{"type": "RolloutInProgress", "reason": "Active|Inactive|Suspended|Waiting", ...}]}
	statusField := `COALESCE(
		(SELECT condition->>'reason'
		 FROM jsonb_array_elements(status->'conditions') AS condition
		 WHERE condition->>'type' = 'RolloutInProgress'
		 LIMIT 1),
		'Inactive'
	)`
	query = query.Select(
		"org_id as org_id",
		statusField+" as status",
		"COUNT(*) as count",
	).Group("org_id, " + statusField)

	var results []CountByRolloutStatusResult
	err = query.Scan(&results).Error
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return results, nil
}
