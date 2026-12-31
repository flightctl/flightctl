package service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/identity"
	orgmodel "github.com/flightctl/flightctl/internal/org/model"
	instanceservice "github.com/flightctl/flightctl/internal/service/instance"
	"github.com/flightctl/flightctl/internal/store"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	transport "github.com/flightctl/flightctl/internal/transport/v1beta1"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	"github.com/stretchr/testify/require"
)

var _ = Describe("Parent connection API", func() {
	It("persists and filters parent connection state", func() {
		t := GinkgoT()
		ctx := context.Background()
		require.NoError(t, integrationstack.EnsureRunning(ctx))
		log := flightlog.InitLogs()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "instance_api_", store.InitDB)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, testdb.DeleteTestDB(ctx, log, cfg, db, dbName))
		}()

		instanceStore := instancestore.NewStore(db, log.WithField("pkg", "instance-store"))
		require.NoError(t, instanceStore.InitialMigration(ctx))

		orgAID := uuid.New()
		orgBID := uuid.New()
		instanceID := uuid.New()
		now := time.Now()
		require.NoError(t, instanceStore.SaveExportState(ctx, &model.InstanceExportState{
			Configured:            true,
			State:                 domain.ParentConnectionStateConnected,
			InstanceID:            instanceID,
			DisplayName:           "child",
			ParentURL:             "https://parent:7445",
			ReportIntervalSeconds: 300,
			LastReportTime:        &now,
			Organizations: model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{
				{ID: orgAID.String(), DisplayName: "Org A", Status: "Reported"},
				{ID: orgBID.String(), DisplayName: "Org B", Status: "NotAccepted"},
			}},
			RefusedItemCount: 2,
			RefusedItems: model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: []domain.ParentConnectionRefusedItem{
				{Fingerprint: "fingerprint-a", Name: "edge-a", Organization: orgAID.String(), Reason: "NotGranted"},
				{Fingerprint: "fingerprint-b", Name: "edge-b", Organization: orgBID.String(), Reason: "NotGranted"},
			}},
		}))

		service := instanceservice.NewServiceHandler(instanceStore)
		handler := transport.NewTransportHandler(
			nil, nil, nil, nil, nil, nil, nil, nil, nil, service, nil, nil, nil, nil, nil, nil,
			convert.NewConverter(), nil, nil, nil, nil,
		)

		adminCtx := context.WithValue(ctx, consts.MappedIdentityCtxKey,
			identity.NewMappedIdentity("admin", "uid-admin", nil, nil, true, nil))
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/parentconnection", nil).WithContext(adminCtx)
		handler.GetParentConnection(response, request)
		require.Equal(t, http.StatusOK, response.Code)

		var adminView api.ParentConnection
		require.NoError(t, json.NewDecoder(response.Body).Decode(&adminView))
		require.Equal(t, api.ParentConnectionStateConnected, adminView.State)
		require.Equal(t, instanceID.String(), *adminView.InstanceId)
		require.Equal(t, "child", *adminView.DisplayName)
		require.Equal(t, "https://parent:7445", *adminView.ParentUrl)
		require.Len(t, adminView.Organizations, 2)
		require.Equal(t, int32(2), adminView.RefusedItemCount)
		require.Len(t, adminView.RefusedItems, 2)
		require.Equal(t, "fingerprint-a", adminView.RefusedItems[0].Fingerprint)
		require.Equal(t, "edge-a", adminView.RefusedItems[0].Name)
		require.Equal(t, orgAID.String(), adminView.RefusedItems[0].Organization)
		require.Equal(t, "NotGranted", adminView.RefusedItems[0].Reason)

		orgAdminCtx := context.WithValue(ctx, consts.MappedIdentityCtxKey,
			identity.NewMappedIdentity(
				"org-admin",
				"uid-org-admin",
				[]*orgmodel.Organization{{ID: orgAID}},
				map[string][]string{orgAID.String(): {api.RoleOrgAdmin}},
				false,
				nil,
			))
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodGet, "/api/v1/parentconnection", nil).WithContext(orgAdminCtx)
		handler.GetParentConnection(response, request)
		require.Equal(t, http.StatusOK, response.Code)

		var orgAdminView api.ParentConnection
		require.NoError(t, json.NewDecoder(response.Body).Decode(&orgAdminView))
		require.Len(t, orgAdminView.Organizations, 1)
		require.Equal(t, orgAID.String(), orgAdminView.Organizations[0].Id)
		require.Equal(t, int32(1), orgAdminView.RefusedItemCount)
		require.Len(t, orgAdminView.RefusedItems, 1)
		require.Equal(t, "fingerprint-a", orgAdminView.RefusedItems[0].Fingerprint)
		require.Equal(t, orgAID.String(), orgAdminView.RefusedItems[0].Organization)

		stale := time.Now().Add(-time.Hour)
		require.NoError(t, instanceStore.SaveExportState(ctx, &model.InstanceExportState{
			Configured:            true,
			State:                 domain.ParentConnectionStateConnected,
			InstanceID:            instanceID,
			ReportIntervalSeconds: 60,
			LastReportTime:        &stale,
			Organizations:         model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{}},
			RefusedItems:          model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: []domain.ParentConnectionRefusedItem{}},
		}))
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodGet, "/api/v1/parentconnection", nil).WithContext(adminCtx)
		handler.GetParentConnection(response, request)
		require.Equal(t, http.StatusOK, response.Code)

		var staleView api.ParentConnection
		require.NoError(t, json.NewDecoder(response.Body).Decode(&staleView))
		require.Equal(t, api.ParentConnectionStateDisconnected, staleView.State)
	})
})
