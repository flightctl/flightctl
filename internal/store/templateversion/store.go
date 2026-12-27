package templateversion

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

type Store interface {
	InitialMigration(ctx context.Context) error

	Create(ctx context.Context, orgId uuid.UUID, templateVersion *domain.TemplateVersion) (*domain.TemplateVersion, error)
	Get(ctx context.Context, orgId uuid.UUID, fleet string, name string) (*domain.TemplateVersion, error)
	List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.TemplateVersionList, error)
	Delete(ctx context.Context, orgId uuid.UUID, fleet string, name string) (bool, error)

	GetLatest(ctx context.Context, orgId uuid.UUID, fleet string) (*domain.TemplateVersion, error)
	UpdateStatus(ctx context.Context, orgId uuid.UUID, resource *domain.TemplateVersion, valid *bool) error
}

type TemplateVersionStore struct {
	dbHandler    *gorm.DB
	log          logrus.FieldLogger
	genericStore *store.GenericStore[*model.TemplateVersion, model.TemplateVersion, domain.TemplateVersion, domain.TemplateVersionList]
}

// Make sure we conform to the Store interface
var _ Store = (*TemplateVersionStore)(nil)

func NewTemplateVersionStore(db *gorm.DB, log logrus.FieldLogger) Store {
	genericStore := store.NewGenericStore[*model.TemplateVersion, model.TemplateVersion, domain.TemplateVersion, domain.TemplateVersionList](
		db,
		log,
		model.NewTemplateVersionFromApiResource,
		(*model.TemplateVersion).ToApiResource,
		model.TemplateVersionsToApiResource,
	)
	return &TemplateVersionStore{dbHandler: db, log: log, genericStore: genericStore}
}

func (s *TemplateVersionStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *TemplateVersionStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)

	if err := db.AutoMigrate(&model.TemplateVersion{}); err != nil {
		return err
	}
	if err := schema.IdentifyByUID(db, "template_versions", "uid", "idx_template_versions_org_name"); err != nil {
		return err
	}

	// Create GIN index for TemplateVersion labels
	if !db.Migrator().HasIndex(&model.TemplateVersion{}, "idx_template_versions_labels") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_template_versions_labels ON template_versions USING GIN (labels)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.TemplateVersion{}, "Labels"); err != nil {
				return err
			}
		}
	}

	// Create GIN index for TemplateVersion annotations
	if !db.Migrator().HasIndex(&model.TemplateVersion{}, "idx_template_versions_annotations") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_template_versions_annotations ON template_versions USING GIN (annotations)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.TemplateVersion{}, "Annotations"); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *TemplateVersionStore) Create(ctx context.Context, orgId uuid.UUID, resource *domain.TemplateVersion) (*domain.TemplateVersion, error) {
	return s.genericStore.Create(ctx, orgId, resource)
}

func (s *TemplateVersionStore) Get(ctx context.Context, orgId uuid.UUID, fleet string, name string) (*domain.TemplateVersion, error) {
	var templateVersion model.TemplateVersion
	result := s.getDB(ctx).Where("org_id = ? AND fleet_name = ? AND name = ?", orgId, fleet, name).Take(&templateVersion)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	apiTemplateVersion, _ := templateVersion.ToApiResource()
	return apiTemplateVersion, nil
}

func (s *TemplateVersionStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.TemplateVersionList, error) {
	return s.genericStore.List(ctx, orgId, listParams)
}

func (s *TemplateVersionStore) GetLatest(ctx context.Context, orgId uuid.UUID, fleet string) (*domain.TemplateVersion, error) {
	var templateVersion model.TemplateVersion
	result := s.getDB(ctx).Model(&templateVersion).Where("org_id = ? AND fleet_name = ?", orgId, fleet).Order("created_at DESC").First(&templateVersion)
	if result.Error != nil {
		return nil, store.ErrorFromGormError(result.Error)
	}
	apiResource, _ := templateVersion.ToApiResource()
	return apiResource, nil
}

func (s *TemplateVersionStore) Delete(ctx context.Context, orgId uuid.UUID, fleet string, name string) (bool, error) {
	result := store.DB(ctx, s.dbHandler).Unscoped().Where("org_id = ? AND fleet_name = ? AND name = ? AND spec IS NOT NULL", orgId, fleet, name).Delete(&model.TemplateVersion{})
	if result.Error != nil {
		return false, store.ErrorFromGormError(result.Error)
	}
	return result.RowsAffected != 0, nil
}

func (s *TemplateVersionStore) UpdateStatus(ctx context.Context, orgId uuid.UUID, resource *domain.TemplateVersion, valid *bool) error {
	if resource == nil {
		return flterrors.ErrResourceIsNil
	}
	if resource.Metadata.Name == nil {
		return flterrors.ErrResourceNameIsNil
	}
	_, ownerName, _ := util.GetResourceOwner(resource.Metadata.Owner)
	updates := map[string]interface{}{
		"status":           model.MakeJSONField(resource.Status),
		"resource_version": gorm.Expr("resource_version +1"),
	}
	if valid != nil {
		updates["valid"] = valid
	}

	result := s.getDB(ctx).Model(&model.TemplateVersion{}).
		Where("org_id = ? AND fleet_name = ? AND name = ?", orgId, ownerName, *resource.Metadata.Name).
		Updates(updates)
	if result.Error != nil {
		return store.ErrorFromGormError(result.Error)
	}

	return nil
}
