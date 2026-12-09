package certificatesigningrequest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormschema "gorm.io/gorm/schema"
)

type Store interface {
	InitialMigration(ctx context.Context) error

	Create(ctx context.Context, orgId uuid.UUID, req *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, error)
	Update(ctx context.Context, orgId uuid.UUID, req *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, error)
	CreateOrUpdate(ctx context.Context, orgId uuid.UUID, certificatesigningrequest *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, bool, error)
	Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.CertificateSigningRequest, error)
	List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.CertificateSigningRequestList, error)
	Delete(ctx context.Context, orgId uuid.UUID, name string) (bool, error)
	WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error
	Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.CertificateSigningRequest, apply CertificateSigningRequestApplyFunc) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, bool, error)
	Revoke(ctx context.Context, orgId uuid.UUID, name string, revocation domain.EnrollmentCertificateRevocation, validate func(*domain.CertificateSigningRequest) error) (*domain.CertificateSigningRequest, bool, error)

	UpdateConditions(ctx context.Context, orgId uuid.UUID, name string, conditions []domain.Condition) error
}

type CertificateSigningRequestStore struct {
	dbHandler            *gorm.DB
	log                  logrus.FieldLogger
	enrollmentSignerName string
	resolver             selector.Resolver
	genericStore         *store.GenericStore[*model.CertificateSigningRequest, model.CertificateSigningRequest, domain.CertificateSigningRequest, domain.CertificateSigningRequestList]
}

// CertificateSigningRequestMutation is the unit apply mutates. Handlers decide all field changes.
// CertificateSigningRequest is nil on the create path until apply assigns it.
type CertificateSigningRequestMutation struct {
	CertificateSigningRequest *domain.CertificateSigningRequest
}

func (m *CertificateSigningRequestMutation) Resource() *domain.CertificateSigningRequest {
	return m.CertificateSigningRequest
}

func (m *CertificateSigningRequestMutation) SetResource(resource *domain.CertificateSigningRequest) {
	m.CertificateSigningRequest = resource
}

func (m *CertificateSigningRequestMutation) Clone() (store.ResourceMutation[domain.CertificateSigningRequest], error) {
	cloned, err := store.CloneJSON(m.CertificateSigningRequest)
	if err != nil {
		return nil, err
	}
	return &CertificateSigningRequestMutation{CertificateSigningRequest: cloned}, nil
}

// RequireExisting returns ErrResourceNotFound when CertificateSigningRequest is nil (create path).
func (m *CertificateSigningRequestMutation) RequireExisting() error {
	if m.CertificateSigningRequest == nil {
		return flterrors.ErrResourceNotFound
	}
	return nil
}

// ApplyRevocation sets the immutable enrollment credential revocation exactly
// once. A repeated apply is a no-op so the first committed revocation wins.
func (m *CertificateSigningRequestMutation) ApplyRevocation(revocation domain.EnrollmentCertificateRevocation) error {
	if err := m.RequireExisting(); err != nil {
		return err
	}
	current := m.Resource()
	if current.Status == nil {
		current.Status = &domain.CertificateSigningRequestStatus{}
	}
	if current.Status.HasRevocation() {
		return store.ErrMutateSkipWrite
	}
	current.Status.Revocation = &revocation
	return nil
}

// CertificateSigningRequestApplyFunc mutates m in place on every Mutate attempt.
type CertificateSigningRequestApplyFunc func(m *CertificateSigningRequestMutation) error

var _ store.ResourceMutation[domain.CertificateSigningRequest] = (*CertificateSigningRequestMutation)(nil)

// Make sure we conform to the Store interface
var _ Store = (*CertificateSigningRequestStore)(nil)

func NewCertificateSigningRequestStore(db *gorm.DB, log logrus.FieldLogger, enrollmentSignerName string) Store {
	genericStore := store.NewGenericStore[*model.CertificateSigningRequest, model.CertificateSigningRequest, domain.CertificateSigningRequest, domain.CertificateSigningRequestList](
		db,
		log,
		func(resource *domain.CertificateSigningRequest) (*model.CertificateSigningRequest, error) {
			return certificateSigningRequestToModel(resource, enrollmentSignerName)
		},
		(*model.CertificateSigningRequest).ToApiResource,
		model.CertificateSigningRequestsToApiResource,
	)
	return &CertificateSigningRequestStore{
		dbHandler:            db,
		log:                  log,
		enrollmentSignerName: enrollmentSignerName,
		resolver:             newEnrollmentCredentialResolver(enrollmentSignerName),
		genericStore:         genericStore,
	}
}

// enrollmentCredentialResolver adds the derived enrollmentCredential selector
// on top of the model's native selectors. The selector compares the CSR's
// signer to the server's configured enrollment signer, so clients do not need
// to know the deployment-specific signer name.
type enrollmentCredentialResolver struct {
	selector.Resolver
	signerName string
}

func newEnrollmentCredentialResolver(signerName string) selector.Resolver {
	base, err := selector.SelectorFieldResolver(&model.CertificateSigningRequest{})
	if err != nil {
		base = selector.EmptyResolver{}
	}
	return &enrollmentCredentialResolver{Resolver: base, signerName: signerName}
}

func (r *enrollmentCredentialResolver) ResolveFields(name selector.SelectorName) ([]*selector.SelectorField, error) {
	if name.String() == "enrollmentCredential" {
		if r.signerName == "" {
			return []*selector.SelectorField{{
				Type:      selector.Bool,
				FieldName: "false",
				FieldType: gormschema.Bool,
			}}, nil
		}
		return []*selector.SelectorField{{
			Type:      selector.Bool,
			FieldName: fmt.Sprintf("(spec ->> 'signerName' = %s)", sqlStringLiteral(r.signerName)),
			FieldType: gormschema.Bool,
		}}, nil
	}
	return r.Resolver.ResolveFields(name)
}

func (r *enrollmentCredentialResolver) List() []selector.SelectorName {
	return append(r.Resolver.List(), selector.NewSelectorName("enrollmentCredential"))
}

func sqlStringLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// certificateSigningRequestToModel derives the private leaf digest only for enrollment CSRs.
// Other signers are intentionally excluded so the digest index stays small.
func certificateSigningRequestToModel(resource *domain.CertificateSigningRequest, enrollmentSignerName string) (*model.CertificateSigningRequest, error) {
	modelResource, err := model.NewCertificateSigningRequestFromApiResource(resource)
	if err != nil {
		return nil, err
	}
	if enrollmentSignerName == "" || modelResource.Spec == nil || modelResource.Spec.Data.SignerName != enrollmentSignerName || modelResource.Status == nil {
		return modelResource, nil
	}
	modelResource.CertificateDigest = model.CertificateSigningRequestCertificateDigest(modelResource.Status.Data.Certificate)
	return modelResource, nil
}

func (s *CertificateSigningRequestStore) getDB(ctx context.Context) *gorm.DB {
	return store.DB(ctx, s.dbHandler)
}

func (s *CertificateSigningRequestStore) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return store.WithTransaction(ctx, s.dbHandler, fn)
}

func (s *CertificateSigningRequestStore) InitialMigration(ctx context.Context) error {
	db := s.getDB(ctx)

	if err := db.AutoMigrate(&model.CertificateSigningRequest{}); err != nil {
		return err
	}
	if !db.Migrator().HasIndex(&model.CertificateSigningRequest{}, "idx_csr_org_certificate_digest") {
		if err := db.Exec("CREATE INDEX idx_csr_org_certificate_digest ON certificate_signing_requests (org_id, certificate_digest)").Error; err != nil {
			return err
		}
	}
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_csr_org_signer_name ON certificate_signing_requests (org_id, (spec->>'signerName'))").Error; err != nil {
			return err
		}
	}

	// Create GIN index for CertificateSigningRequest labels
	if !db.Migrator().HasIndex(&model.CertificateSigningRequest{}, "idx_csr_labels") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_csr_labels ON certificate_signing_requests USING GIN (labels)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.CertificateSigningRequest{}, "Labels"); err != nil {
				return err
			}
		}
	}

	// Create GIN index for CertificateSigningRequest annotations
	if !db.Migrator().HasIndex(&model.CertificateSigningRequest{}, "idx_csr_annotations") {
		if db.Dialector.Name() == "postgres" {
			if err := db.Exec("CREATE INDEX idx_csr_annotations ON certificate_signing_requests USING GIN (annotations)").Error; err != nil {
				return err
			}
		} else {
			if err := db.Migrator().CreateIndex(&model.CertificateSigningRequest{}, "Annotations"); err != nil {
				return err
			}
		}
	}

	return nil
}

// Warning: this is a user-facing function and will set the Status to nil
func (s *CertificateSigningRequestStore) Create(ctx context.Context, orgId uuid.UUID, resource *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, error) {
	return s.genericStore.Create(ctx, orgId, resource)
}

// Warning: this is a user-facing function and will set the Status to nil
func (s *CertificateSigningRequestStore) Update(ctx context.Context, orgId uuid.UUID, resource *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, error) {
	return s.genericStore.Update(ctx, orgId, resource, nil, nil)
}

func (s *CertificateSigningRequestStore) CreateOrUpdate(ctx context.Context, orgId uuid.UUID, resource *domain.CertificateSigningRequest) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, bool, error) {
	return s.genericStore.CreateOrUpdate(ctx, orgId, resource, nil, nil)
}

func (s *CertificateSigningRequestStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.CertificateSigningRequest, error) {
	return s.genericStore.Get(ctx, orgId, name)
}

func (s *CertificateSigningRequestStore) List(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.CertificateSigningRequestList, error) {
	return s.genericStore.ListWithQuery(ctx, orgId, listParams, nil, store.WithSelectorResolver(s.resolver))
}

func (s *CertificateSigningRequestStore) Delete(ctx context.Context, orgId uuid.UUID, name string) (bool, error) {
	db := s.getDB(ctx)
	result := db.Exec(`
		DELETE FROM certificate_signing_requests
		WHERE org_id = CAST(@org_id AS uuid)
		  AND name = CAST(@name AS text)
		  AND spec IS NOT NULL
		  AND NOT (
			  status->'revocation' IS NOT NULL
			  AND jsonb_typeof(status->'revocation') = 'object'
			  AND status->'revocation'->>'flaggingCompletedAt' IS NULL
		  )
	`, map[string]interface{}{"org_id": orgId, "name": name})
	if result.Error != nil {
		return false, store.ErrorFromGormError(result.Error)
	}
	if result.RowsAffected > 0 {
		return true, nil
	}

	var existing int64
	if err := db.Raw(`
		SELECT COUNT(*)
		FROM certificate_signing_requests
		WHERE org_id = CAST(@org_id AS uuid)
		  AND name = CAST(@name AS text)
		  AND spec IS NOT NULL
	`, map[string]interface{}{"org_id": orgId, "name": name}).Scan(&existing).Error; err != nil {
		return false, store.ErrorFromGormError(err)
	}
	if existing > 0 {
		return false, flterrors.ErrRevocationConsequencesPending
	}
	return false, nil
}

// Mutate applies an atomic create-or-update; apply decides which resource fields change.
func (s *CertificateSigningRequestStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.CertificateSigningRequest, apply CertificateSigningRequestApplyFunc) (*domain.CertificateSigningRequest, *domain.CertificateSigningRequest, bool, error) {
	if previous != nil && lo.FromPtr(previous.Metadata.Name) != name {
		previous = nil
	}
	hooks := store.MutateHooks[domain.CertificateSigningRequest]{
		MaxRetries: lo.ToPtr(0),
		Wrap: func(current *domain.CertificateSigningRequest) store.ResourceMutation[domain.CertificateSigningRequest] {
			return &CertificateSigningRequestMutation{CertificateSigningRequest: current}
		},
		PersistCreate: func(ctx context.Context, orgId uuid.UUID, mutation store.ResourceMutation[domain.CertificateSigningRequest]) (*domain.CertificateSigningRequest, error) {
			return s.Create(ctx, orgId, mutation.Resource())
		},
		PersistUpdate: s.persistMutation,
	}
	return s.genericStore.Mutate(ctx, orgId, name, previous, hooks, func(mutation store.ResourceMutation[domain.CertificateSigningRequest]) error {
		return apply(mutation.(*CertificateSigningRequestMutation))
	})
}

func (s *CertificateSigningRequestStore) persistMutation(ctx context.Context, orgId uuid.UUID, name string, before *domain.CertificateSigningRequest, mutation store.ResourceMutation[domain.CertificateSigningRequest]) (bool, error) {
	if mutation.Resource() == nil || mutation.Resource().Status == nil {
		return false, flterrors.ErrResourceIsNil
	}
	if before.Metadata.CreationTimestamp == nil {
		return false, flterrors.ErrResourceVersionConflict
	}
	record, err := certificateSigningRequestToModel(before, s.enrollmentSignerName)
	if err != nil {
		return false, err
	}
	record.OrgID = orgId
	proposed, err := certificateSigningRequestToModel(mutation.Resource(), s.enrollmentSignerName)
	if err != nil {
		return false, err
	}
	digest := proposed.CertificateDigest
	if digest == nil && before.Status != nil && before.Status.Certificate != nil {
		var stored model.CertificateSigningRequest
		err := s.getDB(ctx).Select("certificate_digest").
			Where("org_id = ? AND name = ? AND created_at = ?", orgId, name, *before.Metadata.CreationTimestamp).
			Take(&stored).Error
		switch {
		case err == nil:
			digest = preserveExistingCertificateDigest(stored.CertificateDigest, before, mutation.Resource())
		case errors.Is(err, gorm.ErrRecordNotFound):
			// The row was deleted or recreated concurrently. Let the CAS update below
			// report the conflict instead of turning it into a not-found error.
		default:
			return false, store.ErrorFromGormError(err)
		}
	}
	updates := map[string]interface{}{
		"status":             proposed.Status,
		"certificate_digest": digest,
		"resource_version":   gorm.Expr("COALESCE(resource_version, 0) + 1"),
	}
	if !proposed.HasSameSpecAs(record) {
		updates["spec"] = proposed.Spec
		updates["generation"] = gorm.Expr("COALESCE(generation, 0) + 1")
	}
	if !reflect.DeepEqual(proposed.Labels, record.Labels) {
		updates["labels"] = proposed.Labels
	}
	if !reflect.DeepEqual(proposed.Annotations, record.Annotations) {
		updates["annotations"] = proposed.Annotations
	}
	result := s.getDB(ctx).Model(record).
		Where("org_id = ? AND name = ? AND created_at = ? AND (resource_version IS NULL OR resource_version = ?)", orgId, name, *before.Metadata.CreationTimestamp, lo.FromPtr(record.ResourceVersion)).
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

func (s *CertificateSigningRequestStore) UpdateConditions(ctx context.Context, orgId uuid.UUID, name string, conditions []domain.Condition) error {
	_, _, _, err := s.Mutate(ctx, orgId, name, nil, func(mutation *CertificateSigningRequestMutation) error {
		if err := mutation.RequireExisting(); err != nil {
			return err
		}
		current := mutation.Resource()
		if current.Status == nil {
			current.Status = &domain.CertificateSigningRequestStatus{}
		}
		changed := false
		for _, condition := range conditions {
			if domain.SetStatusCondition(&current.Status.Conditions, condition) {
				changed = true
			}
		}
		if !changed {
			return store.ErrMutateSkipWrite
		}
		return nil
	})
	return err
}

// preserveExistingCertificateDigest avoids erasing the private leaf selector when
// a status-only mutation leaves the retained certificate unchanged but the
// configured enrollment signer no longer matches the CSR's signer.
func preserveExistingCertificateDigest(existing *string, before, after *domain.CertificateSigningRequest) *string {
	if existing == nil || before == nil || after == nil || before.Status == nil || after.Status == nil {
		return nil
	}
	if before.Status.Certificate == nil || after.Status.Certificate == nil {
		return nil
	}
	if !sameRetainedCertificate(before.Status.Certificate, after.Status.Certificate) {
		return nil
	}
	return existing
}

func sameRetainedCertificate(a, b *[]byte) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return bytes.Equal(*a, *b)
}

// Revoke records the first revocation and disables the bound policies in the
// same transaction. A repeated revocation preserves the original CSR status
// and also disables any policies left enabled by an older revocation.
func (s *CertificateSigningRequestStore) Revoke(ctx context.Context, orgId uuid.UUID, name string, revocation domain.EnrollmentCertificateRevocation, validate func(*domain.CertificateSigningRequest) error) (*domain.CertificateSigningRequest, bool, error) {
	var updated *domain.CertificateSigningRequest
	var changed bool
	revoke := func(txCtx context.Context) error {
		var err error
		updated, changed, err = s.recordRevocation(txCtx, orgId, name, revocation, validate)
		if err != nil {
			return err
		}
		// Preserve the policy binding and status, including its lifetime count.
		return s.getDB(txCtx).Model(&model.EnrollmentApprovalPolicy{}).
			Where("org_id = ? AND certificate_name = ? AND spec->'enabled' = 'true'::jsonb", orgId, name).
			Updates(map[string]any{
				"spec":             gorm.Expr("jsonb_set(spec, '{enabled}', 'false'::jsonb)"),
				"resource_version": gorm.Expr("COALESCE(resource_version, 0) + 1"),
				"generation":       gorm.Expr("COALESCE(generation, 0) + 1"),
			}).Error
	}
	var err error
	if store.InTransaction(ctx) {
		err = revoke(ctx)
	} else {
		err = s.WithTransaction(ctx, revoke)
	}
	if err != nil {
		return nil, false, err
	}
	return updated, changed, nil
}

func (s *CertificateSigningRequestStore) recordRevocation(ctx context.Context, orgId uuid.UUID, name string, revocation domain.EnrollmentCertificateRevocation, validate func(*domain.CertificateSigningRequest) error) (*domain.CertificateSigningRequest, bool, error) {
	updated, before, _, err := s.Mutate(ctx, orgId, name, nil, func(mutation *CertificateSigningRequestMutation) error {
		if err := mutation.RequireExisting(); err != nil {
			return err
		}
		if validate != nil {
			if err := validate(mutation.Resource()); err != nil {
				return err
			}
		}
		return mutation.ApplyRevocation(revocation)
	})
	if errors.Is(err, flterrors.ErrNoRowsUpdated) {
		// Mutate cannot return the row when its compare-and-swap misses, so
		// reload to return the current row when a concurrent caller already
		// revoked it.
		current, getErr := s.Get(ctx, orgId, name)
		switch {
		case getErr == nil:
			if current.Status != nil && current.Status.HasRevocation() {
				return current, false, nil
			}
		case errors.Is(getErr, flterrors.ErrResourceNotFound):
			// The row was deleted concurrently; report the CAS conflict below.
		default:
			return nil, false, getErr
		}
	}
	return updated, revocationApplied(updated, before, err), err
}

// revocationApplied reports whether a Revoke call introduced the revocation.
func revocationApplied(updated, before *domain.CertificateSigningRequest, err error) bool {
	if err != nil || updated == nil || updated.Status == nil || updated.Status.Revocation == nil {
		return false
	}
	return before == nil || before.Status == nil || !before.Status.HasRevocation()
}
