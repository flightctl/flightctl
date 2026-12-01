package enrollmentrequest

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AdmissionSource string

const (
	AdmissionManual AdmissionSource = "manual"
	AdmissionPolicy AdmissionSource = "policy"
)

type AdmissionSnapshot struct {
	Credential *domain.CertificateSigningRequest
	Policies   []domain.EnrollmentApprovalPolicy
	Request    *domain.EnrollmentRequest
}

type AdmissionDecision struct {
	PolicyName string
	Events     []domain.Event
}

type AdmissionApply func(context.Context, *AdmissionSnapshot) (*AdmissionDecision, error)

var ErrAdmissionOutcomeUnknown = errors.New("enrollment admission outcome is unknown")

func Pending(request *domain.EnrollmentRequest) bool {
	return request.Status == nil || (request.Status.Certificate == nil &&
		(request.Status.Approval == nil || !request.Status.Approval.Approved) &&
		!domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestApproved) &&
		!domain.IsStatusConditionTrue(request.Status.Conditions, domain.ConditionTypeEnrollmentRequestDenied))
}

func (s *EnrollmentRequestStore) Admit(ctx context.Context, orgID uuid.UUID, name string, source AdmissionSource, apply AdmissionApply) (*domain.EnrollmentRequest, error) {
	if store.InTransaction(ctx) {
		return nil, errors.New("admission requires ownership of the commit boundary")
	}
	var result *domain.EnrollmentRequest
	var attempt *model.EnrollmentRequest
	// An insert that already holds the credential's FK lock can commit while
	// admission waits. Read the policies with a fresh snapshot after that wait.
	err := store.WithTransaction(ctx, s.dbHandler, func(txCtx context.Context) error {
		tx := s.getDB(txCtx)
		request, credential, policies, err := lockAdmission(tx, orgID, name, source)
		if err != nil {
			return err
		}
		if request.AdmissionID != nil {
			result, err = committedAdmission(tx, request)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("committed admission result is unavailable")
			}
			return err
		}
		snapshot, err := admissionSnapshot(request, credential, policies)
		if err != nil {
			return err
		}
		decision, err := apply(txCtx, snapshot)
		if errors.Is(err, store.ErrMutateSkipWrite) {
			result = snapshot.Request
			return nil
		}
		if err != nil {
			return err
		}
		result, err = persistAdmission(tx, request, policies, snapshot.Request, source, decision)
		if err == nil && decision != nil && source == AdmissionManual {
			attempt = request
		}
		return err
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err == nil {
		return result, nil
	}
	if attempt == nil {
		return nil, store.ErrorFromGormError(err)
	}
	// A manual caller needs the result of this attempt, even if the same
	// device name has already started a new enrollment.
	resolved, resolveErr := s.resolveAdmission(ctx, attempt)
	if resolveErr != nil {
		return nil, errors.Join(ErrAdmissionOutcomeUnknown, err, resolveErr)
	}
	if resolved != nil {
		return resolved, nil
	}
	return nil, err
}

func lockAdmission(tx *gorm.DB, orgID uuid.UUID, name string, source AdmissionSource) (*model.EnrollmentRequest, *model.CertificateSigningRequest, []model.EnrollmentApprovalPolicy, error) {
	var initial model.EnrollmentRequest
	if err := tx.Where("org_id = ? AND name = ?", orgID, name).Take(&initial).Error; err != nil {
		return nil, nil, nil, store.ErrorFromGormError(err)
	}
	binding := credentialBinding(&initial)
	var credential *model.CertificateSigningRequest
	var policies []model.EnrollmentApprovalPolicy
	lock := clause.Locking{Strength: "UPDATE"}
	if binding != "" && initial.AdmissionID == nil {
		var record model.CertificateSigningRequest
		err := tx.Clauses(lock).Where("org_id = ? AND name = ?", orgID, binding).Take(&record).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, store.ErrorFromGormError(err)
		}
		if err == nil {
			credential = &record
			// Include disabled rows in the lock so enable and update races
			// are serialized before the enabled set is selected.
			if source == AdmissionPolicy {
				if err := tx.Clauses(lock).Where("org_id = ? AND certificate_name = ?", orgID, binding).Order("name").Find(&policies).Error; err != nil {
					return nil, nil, nil, err
				}
			}
		}
	}
	var request model.EnrollmentRequest
	if err := tx.Clauses(lock).Where("org_id = ? AND name = ?", orgID, name).Take(&request).Error; err != nil {
		return nil, nil, nil, store.ErrorFromGormError(err)
	}
	if !request.CreatedAt.Equal(initial.CreatedAt) || credentialBinding(&request) != binding {
		return nil, nil, nil, flterrors.ErrResourceVersionConflict
	}
	return &request, credential, policies, nil
}

func credentialBinding(request *model.EnrollmentRequest) string {
	if request.Status == nil {
		return ""
	}
	return lo.FromPtr(request.Status.Data.EnrollmentCertificateName)
}

func admissionSnapshot(request *model.EnrollmentRequest, credential *model.CertificateSigningRequest, policies []model.EnrollmentApprovalPolicy) (*AdmissionSnapshot, error) {
	resource, err := request.ToApiResource()
	if err != nil {
		return nil, err
	}
	snapshot := &AdmissionSnapshot{Request: resource}
	if credential != nil {
		snapshot.Credential, err = credential.ToApiResource()
		if err != nil {
			return nil, err
		}
	}
	for _, policy := range policies {
		if policy.Spec == nil || !policy.Spec.Data.Enabled {
			continue
		}
		candidate, err := policy.ToApiResource()
		if err != nil {
			return nil, err
		}
		snapshot.Policies = append(snapshot.Policies, *candidate)
	}
	return snapshot, nil
}

func (s *EnrollmentRequestStore) resolveAdmission(ctx context.Context, attempt *model.EnrollmentRequest) (*domain.EnrollmentRequest, error) {
	var result *domain.EnrollmentRequest
	err := store.WithTransaction(ctx, s.dbHandler, func(txCtx context.Context) error {
		tx := s.getDB(txCtx)
		// Wait for a still-running original transaction before treating a
		// missing ledger row as a rollback.
		var current model.EnrollmentRequest
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("org_id = ? AND name = ?", attempt.OrgID, attempt.Name).Find(&current).Error; err != nil {
			return err
		}
		var err error
		result, err = committedAdmission(tx, attempt)
		if errors.Is(err, gorm.ErrRecordNotFound) && current.CreatedAt.Equal(attempt.CreatedAt) && current.AdmissionID == nil {
			return nil
		}
		return err
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return result, err
}

func committedAdmission(tx *gorm.DB, request *model.EnrollmentRequest) (*domain.EnrollmentRequest, error) {
	var prior model.EnrollmentAdmission
	if err := tx.Where("org_id = ? AND name = ? AND admission_id = ?", request.OrgID, request.Name, request.AdmissionID).Take(&prior).Error; err != nil {
		return nil, err
	}
	if prior.EnrollmentRequest == nil {
		return nil, errors.New("committed admission result is unavailable")
	}
	result := &prior.EnrollmentRequest.Data
	if prior.CertificateName != credentialBinding(request) || request.Spec == nil || result.Spec.Csr != request.Spec.Data.Csr || result.Metadata.CreationTimestamp == nil || !result.Metadata.CreationTimestamp.Equal(request.CreatedAt) {
		return nil, flterrors.ErrResourceVersionConflict
	}
	return result, nil
}

func persistAdmission(tx *gorm.DB, request *model.EnrollmentRequest, policies []model.EnrollmentApprovalPolicy, resource *domain.EnrollmentRequest, source AdmissionSource, decision *AdmissionDecision) (*domain.EnrollmentRequest, error) {
	updates := map[string]interface{}{"status": model.MakeJSONField(resource.Status), "resource_version": gorm.Expr("COALESCE(resource_version, 0) + 1")}
	var admission *model.EnrollmentAdmission
	if decision != nil {
		if resource.Status == nil || resource.Status.Certificate == nil || resource.Status.Approval == nil || !resource.Status.Approval.Approved {
			return nil, errors.New("admission did not produce an approved certificate")
		}
		admission = &model.EnrollmentAdmission{
			Resource: model.Resource{OrgID: request.OrgID, Name: request.Name}, AdmissionID: uuid.New(),
			Source: string(source), Actor: resource.Status.Approval.ApprovedBy, CertificateName: credentialBinding(request),
			PolicyName: decision.PolicyName, Events: model.MakeJSONField(decision.Events),
		}
		if source == AdmissionPolicy {
			var err error
			admission.PolicyVersion, err = countAdmission(tx, policies, decision.PolicyName)
			if err != nil {
				return nil, err
			}
		}
		updates["admission_id"] = admission.AdmissionID
		updates["labels"] = lo.FromPtr(resource.Metadata.Labels)
	}
	updated := tx.Model(request).Where("org_id = ? AND name = ?", request.OrgID, request.Name).Clauses(clause.Returning{}).Updates(updates)
	if updated.Error != nil {
		return nil, updated.Error
	}
	if updated.RowsAffected != 1 {
		return nil, flterrors.ErrResourceVersionConflict
	}
	result, err := request.ToApiResource()
	if err != nil {
		return nil, err
	}
	if admission != nil {
		admission.EnrollmentRequest = model.MakeJSONField(*result)
		if err := tx.Create(admission).Error; err != nil {
			return nil, err
		}
	}
	return result, nil
}

func countAdmission(tx *gorm.DB, policies []model.EnrollmentApprovalPolicy, name string) (string, error) {
	for _, policy := range policies {
		if policy.Name != name || policy.Spec == nil || !policy.Spec.Data.Enabled {
			continue
		}
		status := lo.FromPtr(policy.Status).Data
		limit := policy.Spec.Data.ApprovalLimit
		if status.EnrollmentCount < 0 || status.EnrollmentCount == math.MaxInt64 || (limit != nil && status.EnrollmentCount >= int64(*limit)) {
			return "", errors.New("policy approval limit reached")
		}
		version := ""
		if policy.ResourceVersion != nil {
			version = strconv.FormatInt(*policy.ResourceVersion, 10)
		}
		status.EnrollmentCount++
		updated := tx.Model(&policy).Where("org_id = ? AND name = ?", policy.OrgID, policy.Name).
			Updates(map[string]interface{}{"status": model.MakeJSONField(status), "resource_version": gorm.Expr("COALESCE(resource_version, 0) + 1")})
		if updated.Error != nil {
			return "", updated.Error
		}
		if updated.RowsAffected != 1 {
			return "", flterrors.ErrResourceVersionConflict
		}
		return version, nil
	}
	return "", flterrors.ErrResourceVersionConflict
}

func (s *EnrollmentRequestStore) PendingNames(ctx context.Context, orgID uuid.UUID, certificate, after string, limit int) ([]string, error) {
	var names []string
	err := s.getDB(ctx).Model(&model.EnrollmentRequest{}).
		Where("org_id = ? AND name > ? AND status->>'enrollmentCertificateName' = ?", orgID, after, certificate).
		Where("COALESCE(status->'approval'->>'approved', 'false') <> 'true' AND status->>'certificate' IS NULL").
		Where(`NOT jsonb_path_exists(COALESCE(status, '{}'::jsonb), '$.conditions[*] ? ((@.type == "Approved" || @.type == "Denied") && @.status == "True")')`).
		Order("name").Limit(limit).Pluck("name", &names).Error
	return names, err
}

func (s *EnrollmentRequestStore) PolicyCertificate(ctx context.Context, orgID uuid.UUID, name string) (string, error) {
	var policy model.EnrollmentApprovalPolicy
	err := s.getDB(ctx).Unscoped().Select("certificate_name").Where("org_id = ? AND name = ?", orgID, name).Take(&policy).Error
	return policy.CertificateName, store.ErrorFromGormError(err)
}

func (s *EnrollmentRequestStore) PublishAdmissions(ctx context.Context, orgID uuid.UUID, publish func(context.Context, uuid.UUID, *domain.Event) error) error {
	if store.InTransaction(ctx) {
		return errors.New("admission publication requires committed state")
	}
	return store.WithTransaction(ctx, s.dbHandler, func(txCtx context.Context) error {
		var admissions []model.EnrollmentAdmission
		tx := s.getDB(txCtx)
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("org_id = ? AND published = false", orgID).Order("name").Limit(100).Find(&admissions).Error; err != nil {
			return err
		}
		for _, admission := range admissions {
			for _, event := range lo.FromPtr(admission.Events).Data {
				if err := publish(ctx, orgID, &event); err != nil {
					return err
				}
			}
			if err := tx.Model(&admission).Update("published", true).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
