package enrollmentrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AdmissionSnapshot struct {
	Request             *domain.EnrollmentRequest
	Credential          *domain.CertificateSigningRequest
	TPMCredentialDigest string
}

func Pending(request *domain.EnrollmentRequest) bool {
	return request.Status == nil || (request.Status.Certificate == nil &&
		(request.Status.Approval == nil || !request.Status.Approval.Approved) &&
		!domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) &&
		!domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
}

func (s *EnrollmentRequestStore) GetAdmissionSnapshot(ctx context.Context, orgID uuid.UUID, name string) (*AdmissionSnapshot, error) {
	db := s.getDB(ctx)
	var record model.EnrollmentRequest
	if err := db.Where("org_id = ? AND name = ? AND spec IS NOT NULL", orgID, name).Take(&record).Error; err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	request, err := record.ToApiResource()
	if err != nil {
		return nil, err
	}
	snapshot := &AdmissionSnapshot{Request: request, TPMCredentialDigest: record.TPMCredentialDigest}
	if request.Status == nil || lo.FromPtr(request.Status.EnrollmentCertificateName) == "" {
		return snapshot, nil
	}
	var credential model.CertificateSigningRequest
	err = db.Where("org_id = ? AND name = ? AND spec IS NOT NULL", orgID, *request.Status.EnrollmentCertificateName).Take(&credential).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return snapshot, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read enrollment credential %q: %w", *request.Status.EnrollmentCertificateName, err)
	}
	snapshot.Credential, err = credential.ToApiResource()
	return snapshot, err
}

func (s *EnrollmentRequestStore) ListEnabledPolicies(ctx context.Context, orgID uuid.UUID, certificateName string) ([]domain.EnrollmentApprovalPolicy, error) {
	var records []model.EnrollmentApprovalPolicy
	err := s.getDB(ctx).Where("org_id = ? AND certificate_name = ? AND spec @> ?", orgID, certificateName, `{"enabled":true}`).
		Order("name").Limit(enrollmentpolicy.MaxCandidates + 1).Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("list enabled enrollment policies for credential %q: %w", certificateName, err)
	}
	policies, err := model.EnrollmentApprovalPoliciesToApiResource(records, nil, nil)
	return policies.Items, err
}

func (s *EnrollmentRequestStore) WithTransaction(ctx context.Context, apply func(context.Context) error) error {
	if store.InTransaction(ctx) {
		return apply(ctx)
	}
	return store.WithTransaction(ctx, s.dbHandler, apply, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// SaveAdmission compares the versions read by the evaluator. When approval
// creates a Device, the caller includes that write in the same transaction.
func (s *EnrollmentRequestStore) SaveAdmission(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, credential *domain.CertificateSigningRequest, policy *domain.EnrollmentApprovalPolicy) (*domain.EnrollmentRequest, error) {
	var result *domain.EnrollmentRequest
	err := s.WithTransaction(ctx, func(txCtx context.Context) error {
		tx := s.getDB(txCtx)
		if credential != nil {
			if err := requireCurrentCredential(tx, orgID, credential.Metadata); err != nil {
				return err
			}
		}
		mutation := &EnrollmentRequestMutation{EnrollmentRequest: request}
		conflict, err := s.persistMutation(txCtx, orgID, *request.Metadata.Name, request, mutation)
		if conflict {
			return flterrors.ErrResourceVersionConflict
		}
		if err != nil {
			return err
		}
		if policy != nil {
			if err := incrementEnrollmentCount(tx, orgID, policy); err != nil {
				return err
			}
		}
		result = mutation.Resource()
		return nil
	})
	if err != nil {
		return nil, store.ErrorFromGormError(err)
	}
	return result, nil
}

func requireCurrentCredential(tx *gorm.DB, orgID uuid.UUID, metadata domain.ObjectMeta) error {
	// Hold a shared lock only during persistence so a concurrent revocation
	// either invalidates this decision or can see the committed Device.
	var credential model.CertificateSigningRequest
	err := tx.Select("name").Clauses(clause.Locking{Strength: "SHARE"}).
		Where("org_id = ? AND name = ? AND created_at = ? AND resource_version IS NOT DISTINCT FROM ?", orgID, metadata.Name, metadata.CreationTimestamp, metadata.ResourceVersion).
		Take(&credential).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return flterrors.ErrResourceVersionConflict
	}
	if err != nil {
		return fmt.Errorf("lock enrollment credential %q for admission: %w", lo.FromPtr(metadata.Name), err)
	}
	return nil
}

func incrementEnrollmentCount(tx *gorm.DB, orgID uuid.UUID, policy *domain.EnrollmentApprovalPolicy) error {
	record, err := model.NewEnrollmentApprovalPolicyFromApiResource(policy)
	if err != nil {
		return err
	}
	uid, err := model.UIDFromAPI(policy.Metadata.Uid)
	if err != nil {
		return err
	}
	count := record.Status.Data.EnrollmentCount
	if !policy.Spec.Enabled || count < 0 || count == math.MaxInt64 || (policy.Spec.ApprovalLimit != nil && count >= int64(*policy.Spec.ApprovalLimit)) {
		return flterrors.ErrResourceVersionConflict
	}
	record.Status.Data.EnrollmentCount++
	// Updates to the policy spec and to its count both change resourceVersion.
	updated := store.WhereObject(tx.Model(&model.EnrollmentApprovalPolicy{}), orgID, uid, record.Name).
		Where("resource_version IS NOT DISTINCT FROM ?", record.ResourceVersion).
		Updates(map[string]any{"status": record.Status, "resource_version": gorm.Expr("COALESCE(resource_version, 0) + 1")})
	if updated.Error != nil {
		return fmt.Errorf("increment enrollment count for policy %q: %w", record.Name, updated.Error)
	}
	if updated.RowsAffected != 1 {
		return flterrors.ErrResourceVersionConflict
	}
	return nil
}

func (s *EnrollmentRequestStore) PendingNames(ctx context.Context, orgID uuid.UUID, after string, limit int) ([]string, error) {
	var names []string
	err := s.getDB(ctx).Model(&model.EnrollmentRequest{}).
		Where("org_id = ? AND name > ? AND spec IS NOT NULL", orgID, after).
		Where("COALESCE(status->'approval'->>'approved', 'false') <> 'true' AND status->>'certificate' IS NULL").
		Where(`NOT jsonb_path_exists(COALESCE(status, '{}'::jsonb), '$.conditions[*] ? ((@.type == "Approved" || @.type == "Denied") && @.status == "True")')`).
		Order("name").Limit(limit).Pluck("name", &names).Error
	return names, err
}
