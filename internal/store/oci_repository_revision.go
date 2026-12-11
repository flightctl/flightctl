package store

import (
	"context"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func OCIRepositoryRevision(ctx context.Context, db *gorm.DB, orgID uuid.UUID) (int64, error) {
	return readOCIRepositoryRevision(DB(ctx, db), orgID)
}

func LockOCIRepositoryRevisionForWrite(ctx context.Context, db *gorm.DB, orgID uuid.UUID) error {
	_, err := readOCIRepositoryRevision(DB(ctx, db).Clauses(clause.Locking{Strength: "NO KEY UPDATE"}), orgID)
	return err
}

// CheckOCIRepositoryRevision keeps the selection inputs stable until the transaction completes.
func CheckOCIRepositoryRevision(ctx context.Context, db *gorm.DB, orgID uuid.UUID, expected int64) error {
	revision, err := readOCIRepositoryRevision(DB(ctx, db).Clauses(clause.Locking{Strength: "SHARE"}), orgID)
	if err != nil {
		return err
	}
	if revision != expected {
		return flterrors.ErrOCIRepositoryRevisionConflict
	}
	return nil
}

func IncrementOCIRepositoryRevision(ctx context.Context, db *gorm.DB, orgID uuid.UUID) error {
	result := DB(ctx, db).Model(&model.Organization{}).Where("id = ?", orgID).
		UpdateColumn("oci_repository_revision", gorm.Expr("oci_repository_revision + 1"))
	return ErrorFromGormError(result.Error)
}

func readOCIRepositoryRevision(db *gorm.DB, orgID uuid.UUID) (int64, error) {
	var org model.Organization
	err := db.Select("oci_repository_revision").Where("id = ?", orgID).Take(&org).Error
	return org.OCIRepositoryRevision, ErrorFromGormError(err)
}
