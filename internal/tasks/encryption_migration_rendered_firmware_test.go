package tasks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/pkg/crypto"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestDeviceEncryptionMigrationIncludesRenderedFirmwareOnlyRows(t *testing.T) {
	oldKeyPath := writeMigrationTestKey(t)
	newKeyPath := writeMigrationTestKey(t)
	oldManager := newMigrationTestManager(t, "old", map[string]string{"old": oldKeyPath})
	rotatingManager := newMigrationTestManager(t, "new", map[string]string{"old": oldKeyPath, "new": newKeyPath})
	retiredManager := newMigrationTestManager(t, "new", map[string]string{"new": newKeyPath})

	plain := []byte(`{"apiVersion":"firmware-transport/v1","token":"transport-canary"}`)
	oldCiphertext, err := oldManager.Encrypt(context.Background(), plain)
	require.NoError(t, err)
	rawCiphertext, err := json.Marshal(string(oldCiphertext))
	require.NoError(t, err)

	db := openTestDB(t)
	require.NoError(t, db.Exec(`CREATE TABLE devices (
		org_id TEXT NOT NULL,
		name TEXT NOT NULL,
		resource_version INTEGER,
		updated_at DATETIME,
		deleted_at DATETIME,
		rendered_config JSON,
		rendered_applications JSON,
		rendered_config_resources JSON,
		rendered_firmware JSON,
		PRIMARY KEY (org_id, name)
	)`).Error)
	org := uuid.New()
	require.NoError(t, db.Exec(
		"INSERT INTO devices (org_id, name, resource_version, rendered_firmware) VALUES (?, ?, ?, ?)",
		org, "firmware-only", 1, rawCiphertext,
	).Error)

	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	migrator := NewEncryptionMigrator(context.Background(), db, rotatingManager, newMemoryCheckpointStore(), nil, nil, nil, logger)
	report, err := migrator.RunBatch(context.Background(), domain.DeviceKind, org)
	require.NoError(t, err)
	require.Equal(t, 1, report.Scanned, "the firmware-only Device must be selected for migration")
	require.Equal(t, 1, report.Updated)
	require.Contains(t, report.KeyIDsInUse, "new")

	var stored model.Device
	require.NoError(t, db.First(&stored, "org_id = ? AND name = ?", org, "firmware-only").Error)
	var migratedCiphertext string
	require.NoError(t, json.Unmarshal(stored.RenderedFirmware.Data, &migratedCiphertext))
	require.Contains(t, migratedCiphertext, "enc:v1:new:")
	require.NotContains(t, string(stored.RenderedFirmware.Data), "transport-canary")

	decrypted, err := retiredManager.Decrypt(context.Background(), []byte(migratedCiphertext))
	require.NoError(t, err, "the binding must remain readable after the old key is retired")
	require.JSONEq(t, string(plain), string(decrypted))
}

func writeMigrationTestKey(t *testing.T) string {
	t.Helper()
	key, err := crypto.GenerateAES256Key()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, []byte(key), 0600))
	return path
}

func newMigrationTestManager(t *testing.T, activeKeyID string, keys map[string]string) *encryption.Manager {
	t.Helper()
	cfg := config.NewDefault()
	keyConfigs := make([]config.EncryptionKeyConfig, 0, len(keys))
	for keyID, path := range keys {
		keyConfigs = append(keyConfigs, config.EncryptionKeyConfig{ID: keyID, Path: path})
	}
	cfg.Encryption = &config.EncryptionConfig{Keys: keyConfigs, ActiveKeyID: activeKeyID}
	strategy, err := encryption.NewV1Strategy(cfg)
	require.NoError(t, err)
	manager := encryption.NewManager()
	manager.RegisterStrategy(strategy, true)
	return manager
}
