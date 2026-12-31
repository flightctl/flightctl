package instance

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	flightctlcrypto "github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestStoreIdentityLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.InitialMigration(ctx))

	identity, err := store.GetIdentity(ctx)
	require.NoError(t, err)
	require.Nil(t, identity)

	original := &model.InstanceIdentity{
		InstanceID: uuid.New(),
		PrivateKey: "private-key",
		CSR:        []byte("csr"),
	}
	require.NoError(t, store.CreateIdentity(ctx, original))

	identity, err = store.GetIdentity(ctx)
	require.NoError(t, err)
	require.NotNil(t, identity)
	require.Equal(t, model.InstanceIdentityRowID, identity.ID)
	require.Equal(t, original.InstanceID, identity.InstanceID)
	require.Equal(t, "private-key", identity.PrivateKey)

	replacement := &model.InstanceIdentity{
		InstanceID: uuid.New(),
		PrivateKey: "replacement",
		CSR:        []byte("replacement"),
	}
	require.NoError(t, store.CreateIdentity(ctx, replacement))
	require.Equal(t, original.InstanceID, replacement.InstanceID)
	require.Equal(t, "private-key", replacement.PrivateKey)
	require.Equal(t, original.CSR, replacement.CSR)
	identity, err = store.GetIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, original.InstanceID, identity.InstanceID)
	require.Equal(t, "private-key", identity.PrivateKey)

	require.NoError(t, store.UpdateIdentityCertificate(ctx, model.InstanceIdentityRowID, []byte("new-csr"), []byte("certificate")))
	identity, err = store.GetIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("new-csr"), identity.CSR)
	require.Equal(t, []byte("certificate"), identity.Certificate)
}

func TestStoreExportStateLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.InitialMigration(ctx))

	state, err := store.GetExportState(ctx)
	require.NoError(t, err)
	require.Nil(t, state)

	instanceID := uuid.New()
	state = &model.InstanceExportState{
		Configured:            true,
		State:                 domain.ParentConnectionStatePending,
		InstanceID:            instanceID,
		DisplayName:           "child",
		ParentURL:             "https://parent:7445",
		ReportIntervalSeconds: 300,
		Organizations: model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{{
			ID:          "org-1",
			DisplayName: "Default",
			Status:      "Reported",
		}}},
		RefusedItemCount: 1,
		RefusedItems: model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: []domain.ParentConnectionRefusedItem{{
			Fingerprint:  "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f",
			Name:         "edge-1",
			Organization: "org-1",
			Reason:       "Invalid",
		}}},
	}
	require.NoError(t, store.SaveExportState(ctx, state))

	state, err = store.GetExportState(ctx)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, model.InstanceExportStateRowID, state.ID)
	require.Equal(t, instanceID, state.InstanceID)
	require.Equal(t, "child", state.DisplayName)
	require.Equal(t, "org-1", state.Organizations.Data[0].ID)
	require.Equal(t, "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", state.RefusedItems.Data[0].Fingerprint)
	require.Equal(t, "edge-1", state.RefusedItems.Data[0].Name)

	state.State = domain.ParentConnectionStateConnected
	state.DisplayName = "updated"
	require.NoError(t, store.SaveExportState(ctx, state))
	state, err = store.GetExportState(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.ParentConnectionStateConnected, state.State)
	require.Equal(t, "updated", state.DisplayName)
}

func TestStoreIdentityEncryptionAtRest(t *testing.T) {
	ctx := context.Background()
	store := newEncryptedTestStore(t)
	require.NoError(t, store.InitialMigration(ctx))

	original := &model.InstanceIdentity{
		InstanceID: uuid.New(),
		PrivateKey: "private-key-pem",
		CSR:        []byte("csr"),
	}
	require.NoError(t, store.CreateIdentity(ctx, original))
	require.Equal(t, "private-key-pem", original.PrivateKey)

	readRawPrivateKey := func() string {
		t.Helper()
		var privateKey string
		require.NoError(t, store.(*InstanceStore).dbHandler.WithContext(ctx).
			Raw("SELECT private_key FROM instance_identity WHERE id = ?", model.InstanceIdentityRowID).
			Scan(&privateKey).Error)
		return privateKey
	}

	rawPrivateKey := readRawPrivateKey()
	require.NotEqual(t, "private-key-pem", rawPrivateKey)
	require.True(t, encryption.IsEncrypted([]byte(rawPrivateKey)))

	identity, err := store.GetIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, "private-key-pem", identity.PrivateKey)

	replacement := &model.InstanceIdentity{
		InstanceID: uuid.New(),
		PrivateKey: "replacement-private-key",
		CSR:        []byte("replacement-csr"),
	}
	require.NoError(t, store.CreateIdentity(ctx, replacement))
	require.Equal(t, original.InstanceID, replacement.InstanceID)
	require.Equal(t, "private-key-pem", replacement.PrivateKey)
	require.Equal(t, original.CSR, replacement.CSR)
	require.Equal(t, rawPrivateKey, readRawPrivateKey())
}

func TestInstanceExportStateJSONBColumns(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.InitialMigration(context.Background()))

	columns, err := store.(*InstanceStore).dbHandler.Migrator().ColumnTypes(&model.InstanceExportState{})
	require.NoError(t, err)
	types := make(map[string]string, len(columns))
	for _, column := range columns {
		types[column.Name()] = column.DatabaseTypeName()
	}
	require.Equal(t, "jsonb", types["organizations"])
	require.Equal(t, "jsonb", types["refused_items"])
}

func newEncryptedTestStore(t *testing.T) Store {
	t.Helper()

	key, err := flightctlcrypto.GenerateAES256Key()
	require.NoError(t, err)
	keyPath := filepath.Join(t.TempDir(), "encryption-key")
	require.NoError(t, os.WriteFile(keyPath, []byte(key), 0o600))

	cfg := config.NewDefault()
	cfg.Encryption = &config.EncryptionConfig{
		Keys:        []config.EncryptionKeyConfig{{ID: "default", Path: keyPath}},
		ActiveKeyID: "default",
	}
	log := logrus.New()
	log.SetLevel(logrus.FatalLevel)
	require.NoError(t, encryption.InitGlobalEncryption(log, cfg))

	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.Use(encryption.NewPlugin(encryption.GlobalManager(), model.EncryptionHandlers())))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return NewStore(db, logrus.New())
}

func newTestStore(t *testing.T) Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return NewStore(db, logrus.New())
}

func TestDeviceReportStateDirtyListingAndAcknowledgementCAS(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.InitialMigration(ctx))
	instanceStore := store.(*InstanceStore)
	db := instanceStore.dbHandler
	require.NoError(t, db.AutoMigrate(&model.DeviceReportState{}))

	orgID := uuid.New()
	acked := int64(1)
	rows := []model.DeviceReportState{
		{OrgID: orgID, Fingerprint: "fp-1", CurrentToken: 2, AckedToken: &acked},
		{OrgID: orgID, Fingerprint: "fp-2", CurrentToken: 3},
		{OrgID: orgID, Fingerprint: "fp-3", CurrentToken: 2, AckedToken: &acked},
		{OrgID: orgID, Fingerprint: "fp-4", CurrentToken: 2, AckedToken: &acked, Deleted: true},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}

	dirty, err := instanceStore.ListDirtyDeviceReportStates(ctx, orgID, "", 2)
	require.NoError(t, err)
	require.Len(t, dirty, 2)
	require.Equal(t, "fp-1", dirty[0].Fingerprint)
	require.Equal(t, "fp-2", dirty[1].Fingerprint)

	dirty, err = instanceStore.ListDirtyDeviceReportStates(ctx, orgID, "fp-2", 10)
	require.NoError(t, err)
	require.Len(t, dirty, 2)
	require.Equal(t, "fp-3", dirty[0].Fingerprint)
	require.Equal(t, "fp-4", dirty[1].Fingerprint)
	require.True(t, dirty[1].Deleted)

	// A stale acknowledgement must not advance a row that changed while the
	// report was in flight.
	advanced, err := instanceStore.AcknowledgeDeviceReport(ctx, orgID, "fp-2", 2)
	require.NoError(t, err)
	require.False(t, advanced)

	advanced, err = instanceStore.AcknowledgeDeviceReport(ctx, orgID, "fp-2", 3)
	require.NoError(t, err)
	require.True(t, advanced)

	// Reapplying the same acknowledgement is safe and does not move the
	// token backwards.
	advanced, err = instanceStore.AcknowledgeDeviceReport(ctx, orgID, "fp-2", 3)
	require.NoError(t, err)
	require.False(t, advanced)

	var stored model.DeviceReportState
	require.NoError(t, db.Where("org_id = ? AND fingerprint = ?", orgID, "fp-2").Take(&stored).Error)
	require.NotNil(t, stored.AckedToken)
	require.Equal(t, int64(3), *stored.AckedToken)
}
