package enrollmentrequest

import (
	"context"
	"database/sql"
	"errors"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *EnrollmentRequestStore) CompleteTPMChallenge(ctx context.Context, orgID uuid.UUID, name string, apply TPMChallengeApply) (*domain.EnrollmentRequest, error) {
	if store.InTransaction(ctx) {
		return nil, errors.New("TPM challenge completion requires ownership of the commit boundary")
	}
	var result *domain.EnrollmentRequest
	err := store.WithTransaction(ctx, s.dbHandler, func(txCtx context.Context) error {
		tx := s.getDB(txCtx)
		request, credential, _, err := lockAdmission(tx, orgID, name, AdmissionManual)
		if err != nil {
			return err
		}
		snapshot, err := admissionSnapshot(request, credential, nil)
		if err != nil {
			return err
		}
		digest, event, err := apply(txCtx, snapshot)
		if err != nil {
			return err
		}
		updated := tx.Model(request).Where("org_id = ? AND name = ?", orgID, name).Clauses(clause.Returning{}).Updates(map[string]any{
			"status":                model.MakeJSONField(snapshot.Request.Status),
			"tpm_credential_digest": digest,
			"resource_version":      gorm.Expr("COALESCE(resource_version, 0) + 1"),
		})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return flterrors.ErrResourceVersionConflict
		}
		if event != nil {
			if err := enqueueEnrollmentEvent(tx, orgID, event); err != nil {
				return err
			}
		}
		result, err = request.ToApiResource()
		return err
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return result, nil
}

func enqueueEnrollmentEvent(tx *gorm.DB, orgID uuid.UUID, event *domain.Event) error {
	return tx.Create(&model.EnrollmentEventPublication{OrgID: orgID, Name: *event.Metadata.Name, Event: model.MakeJSONField(*event)}).Error
}
