package instance

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store interface {
	InitialMigration(ctx context.Context) error
	GetIdentity(ctx context.Context) (*model.InstanceIdentity, error)
	CreateIdentity(ctx context.Context, identity *model.InstanceIdentity) error
	UpdateIdentityCertificate(ctx context.Context, id int, csr, certificate []byte) error
	GetExportState(ctx context.Context) (*model.InstanceExportState, error)
	SaveExportState(ctx context.Context, state *model.InstanceExportState) error
}

type InstanceStore struct {
	dbHandler *gorm.DB
	log       logrus.FieldLogger
}

var _ Store = (*InstanceStore)(nil)

func NewStore(db *gorm.DB, log logrus.FieldLogger) Store {
	return &InstanceStore{dbHandler: db, log: log}
}

func (s *InstanceStore) getDB(ctx context.Context) *gorm.DB {
	return s.dbHandler.WithContext(ctx)
}

func (s *InstanceStore) InitialMigration(ctx context.Context) error {
	return s.getDB(ctx).AutoMigrate(&model.InstanceIdentity{}, &model.InstanceExportState{})
}

func (s *InstanceStore) GetIdentity(ctx context.Context) (*model.InstanceIdentity, error) {
	var identity model.InstanceIdentity
	result := s.getDB(ctx).Take(&identity, "id = ?", model.InstanceIdentityRowID)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, store.ErrorFromGormError(result.Error)
	}
	if err := decryptPrivateKey(ctx, &identity); err != nil {
		return nil, err
	}
	return &identity, nil
}

func (s *InstanceStore) CreateIdentity(ctx context.Context, identity *model.InstanceIdentity) error {
	if identity == nil {
		return fmt.Errorf("cannot create nil instance identity")
	}
	identity.ID = model.InstanceIdentityRowID
	identityToCreate := *identity
	result := s.getDB(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).Create(&identityToCreate)
	if result.Error != nil {
		return store.ErrorFromGormError(result.Error)
	}
	if result.RowsAffected == 0 {
		existing, err := s.GetIdentity(ctx)
		if err != nil {
			return err
		}
		if existing == nil {
			return fmt.Errorf("instance identity not found after conflict")
		}
		*identity = *existing
		return nil
	}
	identityToCreate.PrivateKey = identity.PrivateKey
	*identity = identityToCreate
	return nil
}

func decryptPrivateKey(ctx context.Context, identity *model.InstanceIdentity) error {
	if identity == nil || !strings.HasPrefix(identity.PrivateKey, "enc:") {
		return nil
	}
	plaintext, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(identity.PrivateKey))
	if err != nil {
		return fmt.Errorf("decrypt instance identity private key: %w", err)
	}
	identity.PrivateKey = string(plaintext)
	return nil
}

func (s *InstanceStore) UpdateIdentityCertificate(ctx context.Context, id int, csr, certificate []byte) error {
	result := s.getDB(ctx).Model(&model.InstanceIdentity{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"csr":         csr,
			"certificate": certificate,
		})
	if result.Error != nil {
		return store.ErrorFromGormError(result.Error)
	}
	if result.RowsAffected == 0 {
		return flterrors.ErrResourceNotFound
	}
	return nil
}

func (s *InstanceStore) GetExportState(ctx context.Context) (*model.InstanceExportState, error) {
	var state model.InstanceExportState
	result := s.getDB(ctx).Take(&state, "id = ?", model.InstanceExportStateRowID)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, store.ErrorFromGormError(result.Error)
	}
	return &state, nil
}

func (s *InstanceStore) SaveExportState(ctx context.Context, state *model.InstanceExportState) error {
	if state == nil {
		return fmt.Errorf("cannot save nil instance export state")
	}
	state.ID = model.InstanceExportStateRowID
	result := s.getDB(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		UpdateAll: true,
	}).Create(state)
	if result.Error != nil {
		return store.ErrorFromGormError(result.Error)
	}
	return nil
}
