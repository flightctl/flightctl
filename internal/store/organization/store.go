package organization

import (
	"context"
	"database/sql"
	"errors"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/org"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store interface {
	InitialMigration(ctx context.Context) error

	Create(ctx context.Context, org *model.Organization) (*model.Organization, error)
	UpsertMany(ctx context.Context, orgs []*model.Organization) (UpsertManyResult, error)
	List(ctx context.Context, listParams store.ListParams) ([]*model.Organization, error)
	ListByExternalIDs(ctx context.Context, externalIDs []string) ([]*model.Organization, error)
	ListByIDs(ctx context.Context, ids []string) ([]*model.Organization, error)
	GetByID(ctx context.Context, id uuid.UUID) (*model.Organization, error)
}

// UpsertManyResult distinguishes all resolved organizations from the rows inserted by this transaction.
type UpsertManyResult struct {
	Organizations []*model.Organization
	InsertedIDs   []uuid.UUID
}

type OrganizationStore struct {
	dbHandler *gorm.DB
}

// Ensure OrganizationStore implements the Store interface
var _ Store = (*OrganizationStore)(nil)

const externalIDIndex = "org_external_id_idx"

func NewOrganizationStore(db *gorm.DB) Store {
	return &OrganizationStore{dbHandler: db}
}

func (s *OrganizationStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *OrganizationStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)
	if err := db.AutoMigrate(&model.Organization{}); err != nil {
		return err
	}

	if err := s.createExternalIDIndex(db); err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		defaultOrg := &model.Organization{
			ID:          org.DefaultID,
			ExternalID:  org.DefaultExternalID,
			DisplayName: org.DefaultDisplayName,
		}

		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(defaultOrg)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			return nil
		}

		var existingOrgs []model.Organization
		if err := tx.Where("id = ? OR external_id = ?", org.DefaultID, org.DefaultExternalID).Find(&existingOrgs).Error; err != nil {
			return err
		}
		if len(existingOrgs) != 1 || existingOrgs[0].ID != org.DefaultID || existingOrgs[0].ExternalID != org.DefaultExternalID {
			return errors.New("default organization ID and external ID conflict with an existing organization")
		}

		return nil
	})
}

func (s *OrganizationStore) createExternalIDIndex(db *gorm.DB) error {
	if !db.Migrator().HasIndex(&model.Organization{}, externalIDIndex) {
		if db.Dialector.Name() == "postgres" {
			return db.Exec(`
				CREATE UNIQUE INDEX IF NOT EXISTS ` + externalIDIndex + `
				ON organizations (external_id)
				WHERE external_id <> '';
			`).Error
		} else {
			return db.Migrator().CreateIndex(&model.Organization{}, "ExternalID")
		}
	}
	return nil
}

func (s *OrganizationStore) Create(ctx context.Context, org *model.Organization) (*model.Organization, error) {
	db := s.getDB(ctx)

	if org.ID == uuid.Nil {
		org.ID = uuid.New()
	}

	if org.ExternalID == "" {
		return nil, errors.New("external_id is required")
	}

	if org.DisplayName == "" {
		return nil, errors.New("display_name is required")
	}

	if err := db.Create(org).Error; err != nil {
		return nil, err
	}

	return org, nil
}

func (s *OrganizationStore) UpsertMany(ctx context.Context, orgs []*model.Organization) (UpsertManyResult, error) {
	if len(orgs) == 0 {
		return UpsertManyResult{Organizations: orgs}, nil
	}

	db := s.getDB(ctx)
	now := db.NowFunc()
	values := clause.Values{
		Columns: []clause.Column{{Name: "id"}, {Name: "external_id"}, {Name: "display_name"}, {Name: "created_at"}, {Name: "updated_at"}},
		Values:  make([][]any, 0, len(orgs)),
	}
	externalIDs := make([]string, 0, len(orgs))
	for _, org := range orgs {
		if org.ID == uuid.Nil {
			org.ID = uuid.New()
		}
		if org.ExternalID == "" {
			return UpsertManyResult{}, errors.New("external_id is required")
		}
		if org.DisplayName == "" {
			return UpsertManyResult{}, errors.New("display_name is required")
		}
		createdAt, updatedAt := org.CreatedAt, org.UpdatedAt
		if createdAt.IsZero() {
			createdAt = now
		}
		if updatedAt.IsZero() {
			updatedAt = now
		}
		values.Values = append(values.Values, []any{org.ID, org.ExternalID, org.DisplayName, createdAt, updatedAt})
		externalIDs = append(externalIDs, org.ExternalID)
	}

	var result UpsertManyResult
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`INSERT INTO organizations ?
			ON CONFLICT (external_id) WHERE external_id <> '' DO NOTHING RETURNING id`, values).
			Scan(&result.InsertedIDs).Error; err != nil {
			return err
		}
		// A new statement snapshot sees rows committed by concurrent insert winners.
		return tx.Where("external_id IN ?", externalIDs).Find(&result.Organizations).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return UpsertManyResult{}, err
	}
	return result, nil
}

func (s *OrganizationStore) GetByID(ctx context.Context, id uuid.UUID) (*model.Organization, error) {
	db := s.getDB(ctx)

	var org model.Organization
	result := db.Where("id = ?", id).Take(&org)
	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			return nil, flterrors.ErrResourceNotFound
		}
		return nil, result.Error
	}

	return &org, nil
}

func (s *OrganizationStore) List(ctx context.Context, listParams store.ListParams) ([]*model.Organization, error) {
	db := s.getDB(ctx)

	resolver, err := selector.SelectorFieldResolver(&model.Organization{})
	if err != nil {
		return nil, err
	}

	if listParams.FieldSelector != nil {
		q, p, err := listParams.FieldSelector.Parse(ctx, resolver)
		if err != nil {
			return nil, err
		}
		db = db.Where(q, p...)
	}

	var orgs []*model.Organization
	if err := db.Find(&orgs).Error; err != nil {
		return nil, err
	}

	return orgs, nil
}

func (s *OrganizationStore) ListByExternalIDs(ctx context.Context, externalIDs []string) ([]*model.Organization, error) {
	if len(externalIDs) == 0 {
		return []*model.Organization{}, nil
	}

	db := s.getDB(ctx)

	var orgs []*model.Organization
	if err := db.Where("external_id IN ?", externalIDs).Find(&orgs).Error; err != nil {
		return nil, err
	}

	return orgs, nil
}

func (s *OrganizationStore) ListByIDs(ctx context.Context, ids []string) ([]*model.Organization, error) {
	if len(ids) == 0 {
		return []*model.Organization{}, nil
	}

	db := s.getDB(ctx)

	var orgs []*model.Organization
	if err := db.Where("id IN ?", ids).Find(&orgs).Error; err != nil {
		return nil, err
	}

	return orgs, nil
}
