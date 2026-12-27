package store

import (
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CountByOrgResult holds the result of the group by query
// for organization.
type CountByOrgResult struct {
	OrgID string
	Count int64
}

// CreateMissingRepositories adds a repository without a spec for each name that
// has no repository yet, so that others can refer to it.
func CreateMissingRepositories(db *gorm.DB, orgID uuid.UUID, names []string) error {
	if len(names) == 0 {
		return nil
	}
	repositories := lo.Map(lo.Uniq(names), func(name string, _ int) model.Repository {
		return model.Repository{Resource: model.Resource{OrgID: orgID, Name: name}}
	})
	return ErrorFromGormError(db.Clauses(clause.OnConflict{DoNothing: true}).Create(&repositories).Error)
}
