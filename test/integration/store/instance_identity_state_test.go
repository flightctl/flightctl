package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	"github.com/stretchr/testify/require"
)

var _ = Describe("Instance identity persistence", func() {
	It("persists identity and export state", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		log := flightlog.InitLogs()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "instance_", store.InitDB)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, testdb.DeleteTestDB(ctx, log, cfg, db, dbName))
		}()

		instanceStore := instancestore.NewStore(db, log.WithField("pkg", "instance-store"))
		require.NoError(t, instanceStore.InitialMigration(ctx))

		identity := &model.InstanceIdentity{
			InstanceID: uuid.New(),
			PrivateKey: "private-key-pem",
			CSR:        []byte("csr"),
		}
		require.NoError(t, instanceStore.CreateIdentity(ctx, identity))
		require.Equal(t, model.InstanceIdentityRowID, identity.ID)

		// A second create must keep the original singleton identity.
		second := &model.InstanceIdentity{
			InstanceID: uuid.New(),
			PrivateKey: "other-key",
			CSR:        []byte("other-csr"),
		}
		require.NoError(t, instanceStore.CreateIdentity(ctx, second))
		require.Equal(t, identity.InstanceID, second.InstanceID)

		storedIdentity, err := instanceStore.GetIdentity(ctx)
		require.NoError(t, err)
		require.Equal(t, identity.InstanceID, storedIdentity.InstanceID)
		require.Equal(t, "private-key-pem", storedIdentity.PrivateKey)

		var rawPrivateKey string
		require.NoError(t, db.WithContext(ctx).Raw("SELECT private_key FROM instance_identity WHERE id = ?", model.InstanceIdentityRowID).Scan(&rawPrivateKey).Error)
		require.NotEqual(t, "private-key-pem", rawPrivateKey)
		require.Contains(t, rawPrivateKey, "enc:")

		require.NoError(t, instanceStore.UpdateIdentityCertificate(ctx, identity.ID, []byte("updated-csr"), []byte("certificate")))
		storedIdentity, err = instanceStore.GetIdentity(ctx)
		require.NoError(t, err)
		require.Equal(t, []byte("updated-csr"), storedIdentity.CSR)
		require.Equal(t, []byte("certificate"), storedIdentity.Certificate)

		state := &model.InstanceExportState{
			Configured:            true,
			State:                 domain.ParentConnectionStatePending,
			InstanceID:            identity.InstanceID,
			DisplayName:           "child",
			ParentURL:             "https://parent:7445",
			ReportIntervalSeconds: 300,
			Organizations: model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{
				{ID: "org-a", DisplayName: "Org A", Status: "Reported"},
			}},
			RefusedItemCount: 1,
			RefusedItems: model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: []domain.ParentConnectionRefusedItem{{
				Fingerprint:  "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f",
				Name:         "edge-1",
				Organization: "org-a",
				Reason:       "NotGranted",
			}}},
		}
		require.NoError(t, instanceStore.SaveExportState(ctx, state))

		storedState, err := instanceStore.GetExportState(ctx)
		require.NoError(t, err)
		require.NotNil(t, storedState)
		require.Equal(t, domain.ParentConnectionStatePending, storedState.State)
		require.Equal(t, identity.InstanceID, storedState.InstanceID)
		require.Equal(t, "child", storedState.DisplayName)
		require.Equal(t, "https://parent:7445", storedState.ParentURL)
		require.Equal(t, 300, storedState.ReportIntervalSeconds)
		require.Len(t, storedState.Organizations.Data, 1)
		require.Equal(t, "org-a", storedState.Organizations.Data[0].ID)
		require.Equal(t, 1, storedState.RefusedItemCount)
		require.Len(t, storedState.RefusedItems.Data, 1)
		require.Equal(t, "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", storedState.RefusedItems.Data[0].Fingerprint)
		require.Equal(t, "edge-1", storedState.RefusedItems.Data[0].Name)
		require.Equal(t, "org-a", storedState.RefusedItems.Data[0].Organization)
		require.Equal(t, "NotGranted", storedState.RefusedItems.Data[0].Reason)

		storedState.State = domain.ParentConnectionStateConnected
		storedState.LastErrorReason = ""
		require.NoError(t, instanceStore.SaveExportState(ctx, storedState))
		updatedState, err := instanceStore.GetExportState(ctx)
		require.NoError(t, err)
		require.Equal(t, domain.ParentConnectionStateConnected, updatedState.State)
	})
})
