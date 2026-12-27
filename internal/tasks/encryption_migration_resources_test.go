package tasks

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestInstanceIdentityEncryptionResource(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.InstanceIdentity{}))

	identity := &model.InstanceIdentity{
		ID:         model.InstanceIdentityRowID,
		InstanceID: uuid.New(),
		PrivateKey: "private-key",
		CSR:        []byte("csr"),
	}
	require.NoError(t, db.Create(identity).Error)

	mgr := newLocalEncryptionManager(t)
	resource := newInstanceIdentityEncryptionResource(db, mgr)
	require.Equal(t, model.InstanceIdentityKind, resource.Kind())

	rows, err := resource.NextPage(ctx, uuid.Nil, "", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, uuid.Nil, rows[0].OrgID())
	require.Equal(t, "1", rows[0].Name())

	rows, err = resource.NextPage(ctx, uuid.New(), "", 10)
	require.NoError(t, err)
	require.Empty(t, rows)

	rows, err = resource.NextPage(ctx, uuid.Nil, "1", 10)
	require.NoError(t, err)
	require.Empty(t, rows)

	rows, err = resource.NextPage(ctx, uuid.Nil, "", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	changed, keyIDs, err := rows[0].Migrate(ctx, mgr.Encrypt)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, keyIDs)
	require.NoError(t, rows[0].Persist(ctx))

	var stored model.InstanceIdentity
	require.NoError(t, db.First(&stored, model.InstanceIdentityRowID).Error)
	require.True(t, encryption.IsEncrypted([]byte(stored.PrivateKey)))
}
