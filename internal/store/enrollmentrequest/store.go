package enrollmentrequest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrEnrolledDeviceExists = errors.New("enrolled device exists")

type Store interface {
	InitialMigration(ctx context.Context) error
	GetAdmissionSnapshot(ctx context.Context, orgID uuid.UUID, name string) (*AdmissionSnapshot, error)
	ListEnabledPolicies(ctx context.Context, orgID, certificateUID uuid.UUID) ([]domain.EnrollmentApprovalPolicy, error)
	WithTransaction(ctx context.Context, apply func(context.Context) error) error
	SaveAdmission(ctx context.Context, orgID uuid.UUID, request *domain.EnrollmentRequest, credential *domain.CertificateSigningRequest, policy *domain.EnrollmentApprovalPolicy) (*domain.EnrollmentRequest, error)
	PendingNames(ctx context.Context, orgID uuid.UUID, after string, limit int) ([]string, error)

	Create(ctx context.Context, orgId uuid.UUID, req *domain.EnrollmentRequest) (*domain.EnrollmentRequest, error)
	Update(ctx context.Context, orgId uuid.UUID, req *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, error)
	CreateOrUpdate(ctx context.Context, orgId uuid.UUID, enrollmentrequest *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error)
	Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.EnrollmentRequest, apply EnrollmentRequestApplyFunc) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error)
	Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.EnrollmentRequest, error)
	List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.EnrollmentRequestList, error)
	Delete(ctx context.Context, orgId uuid.UUID, name string) (uuid.UUID, error)
	// DenyEnrollmentRequestsForRevokedCredential denies up to limit pending
	// Enrollment Requests of the credential in one statement. The name is for
	// the message. Callers repeat it until it returns zero rows.
	DenyEnrollmentRequestsForRevokedCredential(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, limit int) (int64, error)
}

type EnrollmentRequestStore struct {
	dbHandler    *gorm.DB
	log          logrus.FieldLogger
	genericStore *store.GenericStore[*model.EnrollmentRequest, model.EnrollmentRequest, domain.EnrollmentRequest, domain.EnrollmentRequestList]
}

// EnrollmentRequestMutation is the unit apply mutates. Handlers decide all field changes.
// EnrollmentRequest is nil on the create path until apply assigns it.
type EnrollmentRequestMutation struct {
	EnrollmentRequest   *domain.EnrollmentRequest
	TPMCredentialDigest *string
}

func (m *EnrollmentRequestMutation) Resource() *domain.EnrollmentRequest {
	return m.EnrollmentRequest
}

func (m *EnrollmentRequestMutation) SetResource(resource *domain.EnrollmentRequest) {
	m.EnrollmentRequest = resource
}

func (m *EnrollmentRequestMutation) Clone() (store.ResourceMutation[domain.EnrollmentRequest], error) {
	cloned, err := store.CloneJSON(m.EnrollmentRequest)
	if err != nil {
		return nil, err
	}
	return &EnrollmentRequestMutation{EnrollmentRequest: cloned, TPMCredentialDigest: m.TPMCredentialDigest}, nil
}

// RequireExisting returns ErrResourceNotFound when EnrollmentRequest is nil (create path).
func (m *EnrollmentRequestMutation) RequireExisting() error {
	if m.EnrollmentRequest == nil {
		return flterrors.ErrResourceNotFound
	}
	return nil
}

// EnrollmentRequestApplyFunc mutates m in place on every Mutate attempt.
type EnrollmentRequestApplyFunc func(m *EnrollmentRequestMutation) error

var _ store.ResourceMutation[domain.EnrollmentRequest] = (*EnrollmentRequestMutation)(nil)

// Make sure we conform to the Store interface
var _ Store = (*EnrollmentRequestStore)(nil)

func NewEnrollmentRequestStore(db *gorm.DB, log logrus.FieldLogger) Store {
	genericStore := store.NewGenericStore[*model.EnrollmentRequest, model.EnrollmentRequest, domain.EnrollmentRequest, domain.EnrollmentRequestList](
		db,
		log,
		model.NewEnrollmentRequestFromApiResource,
		(*model.EnrollmentRequest).ToApiResource,
		model.EnrollmentRequestsToApiResource,
	)
	return &EnrollmentRequestStore{dbHandler: db, log: log, genericStore: genericStore}
}

func (s *EnrollmentRequestStore) getDB(ctx context.Context) *gorm.DB {
	return store.DB(ctx, s.dbHandler)
}

func (s *EnrollmentRequestStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)

	// AutoMigrate would rewrite the locked table to fill the new column.
	if db.Migrator().HasTable("enrollment_requests") {
		if err := schema.AddIdentityColumn(db, "enrollment_requests"); err != nil {
			return err
		}
	}
	if err := db.AutoMigrate(&model.EnrollmentRequest{}); err != nil {
		return err
	}

	// Create GIN index for EnrollmentRequest labels
	if !db.Migrator().HasIndex(&model.EnrollmentRequest{}, "idx_enrollment_requests_labels") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_enrollment_requests_labels ON enrollment_requests USING GIN (labels)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.EnrollmentRequest{}, "Labels"); err != nil {
				return err
			}
		}
	}

	// Create GIN index for EnrollmentRequest annotations
	if !db.Migrator().HasIndex(&model.EnrollmentRequest{}, "idx_enrollment_requests_annotations") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_enrollment_requests_annotations ON enrollment_requests USING GIN (annotations)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.EnrollmentRequest{}, "Annotations"); err != nil {
				return err
			}
		}
	}

	if db.Dialector.Name() == "postgres" {
		if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_enrollment_requests_enrollment_certificate_name
			ON enrollment_requests (org_id, (status->>'enrollmentCertificateName'))
			WHERE deleted_at IS NULL`).Error; err != nil {
			return err
		}
	}

	return nil
}

func (s *EnrollmentRequestStore) Create(ctx context.Context, orgId uuid.UUID, resource *domain.EnrollmentRequest) (*domain.EnrollmentRequest, error) {
	return s.genericStore.Create(ctx, orgId, resource)
}

func (s *EnrollmentRequestStore) Update(ctx context.Context, orgId uuid.UUID, resource *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, error) {
	return s.genericStore.Update(ctx, orgId, resource, nil, nil)
}

func (s *EnrollmentRequestStore) CreateOrUpdate(ctx context.Context, orgId uuid.UUID, resource *domain.EnrollmentRequest) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error) {
	return s.genericStore.CreateOrUpdate(ctx, orgId, resource, nil, nil)
}

func (s *EnrollmentRequestStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.EnrollmentRequest, error) {
	return s.genericStore.Get(ctx, orgId, name)
}

func (s *EnrollmentRequestStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.EnrollmentRequestList, error) {
	return s.genericStore.List(ctx, orgId, listParams)
}

func (s *EnrollmentRequestStore) Delete(ctx context.Context, orgId uuid.UUID, name string) (uuid.UUID, error) {
	var deleted uuid.UUID
	err := store.WithTransaction(ctx, s.dbHandler, func(txCtx context.Context) error {
		tx := s.getDB(txCtx)
		var request model.EnrollmentRequest
		locked := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("org_id = ? AND name = ?", orgId, name).Find(&request)
		if locked.Error != nil {
			return fmt.Errorf("lock enrollment request %q for deletion: %w", name, locked.Error)
		}
		// Read the Device after waiting for any admission that owns the request row.
		var devices int64
		if err := tx.Model(&model.Device{}).Where("org_id = ? AND name = ? AND spec IS NOT NULL", orgId, name).Count(&devices).Error; err != nil {
			return fmt.Errorf("check for device %q before enrollment request deletion: %w", name, err)
		}
		if devices != 0 {
			return ErrEnrolledDeviceExists
		}
		if locked.RowsAffected == 0 {
			return nil
		}
		result := tx.Unscoped().Where("org_id = ? AND uid = ? AND spec IS NOT NULL", orgId, request.UID).Delete(&model.EnrollmentRequest{})
		if result.RowsAffected != 0 {
			deleted = request.UID
		}
		return store.ErrorFromGormError(result.Error)
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return deleted, err
}

// Mutate applies an atomic create-or-update; apply decides which resource fields change.
func (s *EnrollmentRequestStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.EnrollmentRequest, apply EnrollmentRequestApplyFunc) (*domain.EnrollmentRequest, *domain.EnrollmentRequest, bool, error) {
	if previous != nil && lo.FromPtr(previous.Metadata.Name) != name {
		previous = nil
	}
	hooks := store.MutateHooks[domain.EnrollmentRequest]{
		MaxRetries: lo.ToPtr(0),
		Wrap: func(current *domain.EnrollmentRequest) store.ResourceMutation[domain.EnrollmentRequest] {
			return &EnrollmentRequestMutation{EnrollmentRequest: current}
		},
		PersistCreate: func(ctx context.Context, orgId uuid.UUID, mutation store.ResourceMutation[domain.EnrollmentRequest]) (*domain.EnrollmentRequest, error) {
			return s.Create(ctx, orgId, mutation.Resource())
		},
		PersistUpdate: s.persistMutation,
	}
	return s.genericStore.Mutate(ctx, orgId, name, previous, hooks, func(mutation store.ResourceMutation[domain.EnrollmentRequest]) error {
		return apply(mutation.(*EnrollmentRequestMutation))
	})
}

func (s *EnrollmentRequestStore) persistMutation(ctx context.Context, orgId uuid.UUID, _ string, before *domain.EnrollmentRequest, mutation store.ResourceMutation[domain.EnrollmentRequest]) (bool, error) {
	uid, err := model.UIDFromAPI(before.Metadata.Uid)
	if err != nil {
		return false, err
	}
	if uid == uuid.Nil {
		return false, flterrors.ErrResourceVersionConflict
	}
	record, err := model.NewEnrollmentRequestFromApiResource(before)
	if err != nil {
		return false, err
	}
	record.OrgID, record.UID = orgId, uid
	proposed, err := model.NewEnrollmentRequestFromApiResource(mutation.Resource())
	if err != nil {
		return false, err
	}
	updates := map[string]interface{}{
		"status":                     proposed.Status,
		"enrollment_certificate_uid": proposed.EnrollmentCertificateUID,
		"enrollment_policy_uid":      proposed.EnrollmentPolicyUID,
		"resource_version":           gorm.Expr("COALESCE(resource_version, 0) + 1"),
	}
	if digest := mutation.(*EnrollmentRequestMutation).TPMCredentialDigest; digest != nil {
		updates["tpm_credential_digest"] = *digest
	}
	if !proposed.HasSameSpecAs(record) {
		updates["spec"] = proposed.Spec
		updates["generation"] = gorm.Expr("COALESCE(generation, 0) + 1")
		if proposed.Spec.Data.Csr != record.Spec.Data.Csr {
			updates["tpm_credential_digest"] = ""
		}
	}
	if !reflect.DeepEqual(proposed.Labels, record.Labels) {
		updates["labels"] = proposed.Labels
	}
	if !reflect.DeepEqual(proposed.Annotations, record.Annotations) {
		updates["annotations"] = proposed.Annotations
	}
	result := s.getDB(ctx).Model(record).
		Where("org_id = ? AND uid = ? AND resource_version IS NOT DISTINCT FROM ?", orgId, uid, record.ResourceVersion).
		Clauses(clause.Returning{}).Updates(updates)
	if result.Error != nil {
		return false, store.ErrorFromGormError(result.Error)
	}
	if result.RowsAffected != 1 {
		return true, flterrors.ErrNoRowsUpdated
	}
	updated, err := record.ToApiResource()
	mutation.SetResource(updated)
	return false, err
}

// DenyEnrollmentRequestsForRevokedCredential denies up to limit pending
// Enrollment Requests of the credential. Approved and already-denied
// requests are left unchanged, and the denial condition is merged in place.
// Callers repeat the call until it returns zero rows.
func (s *EnrollmentRequestStore) DenyEnrollmentRequestsForRevokedCredential(ctx context.Context, orgId, credentialUID uuid.UUID, credentialName string, limit int) (int64, error) {
	if credentialUID == uuid.Nil || limit <= 0 {
		return 0, nil
	}
	result := s.getDB(ctx).Exec(`
		WITH batch AS (
			SELECT uid
			FROM enrollment_requests
			WHERE org_id = CAST(@org_id AS uuid)
			  AND deleted_at IS NULL
			  AND enrollment_certificate_uid = CAST(@credential_uid AS uuid)
			  AND COALESCE(status->'approval'->>'approved', 'false') <> 'true'
			  AND NOT jsonb_path_exists(
				  COALESCE(status, '{}'::jsonb),
				  CAST(@path AS jsonpath),
				  jsonb_build_object(
					  'approved', CAST(@approved_type AS text),
					  'denied',   CAST(@denied_type AS text),
					  'status',   CAST(@condition_status AS text)
				  )
			  )
			ORDER BY name
			LIMIT CAST(@limit AS integer)
			FOR UPDATE
		)
		UPDATE enrollment_requests er
		SET status = jsonb_set(
				COALESCE(er.status, '{}'::jsonb),
				'{conditions}',
				COALESCE((
					SELECT jsonb_agg(condition_json ORDER BY ordinal)
					FROM jsonb_array_elements(COALESCE(NULLIF(er.status->'conditions', 'null'::jsonb), '[]'::jsonb))
						WITH ORDINALITY AS condition_rows(condition_json, ordinal)
					WHERE condition_json->>'type' NOT IN (CAST(@condition_type AS text), CAST(@pending_type AS text))
				), '[]'::jsonb) || jsonb_build_array(jsonb_build_object(
					'type', CAST(@condition_type AS text),
					'status', CAST(@condition_status AS text),
					'reason', CAST(@condition_reason AS text),
					'message', CAST(@condition_message AS text),
					'lastTransitionTime', to_jsonb(now())
				)),
				true
			),
			resource_version = COALESCE(er.resource_version, 0) + 1
		FROM batch
		WHERE er.org_id = CAST(@org_id AS uuid)
		  AND er.uid = batch.uid
	`, map[string]interface{}{
		"org_id":            orgId,
		"credential_uid":    credentialUID,
		"approved_type":     string(domain.ConditionTypeEnrollmentRequestApproved),
		"denied_type":       string(domain.ConditionTypeEnrollmentRequestDenied),
		"condition_type":    string(domain.ConditionTypeEnrollmentRequestDenied),
		"pending_type":      string(domain.ConditionTypeEnrollmentRequestAutoApprovalPending),
		"condition_status":  string(domain.ConditionStatusTrue),
		"condition_reason":  domain.EnrollmentCredentialRevokedReason,
		"condition_message": domain.EnrollmentCredentialRevokedEnrollmentRequestMessage(credentialName),
		"path":              "$.conditions[*] ? ((@.type == $approved || @.type == $denied) && @.status == $status)",
		"limit":             limit,
	})
	if result.Error != nil {
		return 0, store.ErrorFromGormError(result.Error)
	}
	return result.RowsAffected, nil
}
