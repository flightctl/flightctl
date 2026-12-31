package transportv1beta1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	instanceservice "github.com/flightctl/flightctl/internal/service/instance"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestGetParentConnection(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	service := instanceservice.NewMockService(gomock.NewController(t))
	service.EXPECT().GetParentConnection(gomock.Any()).Return(&domain.ParentConnection{
		State:          domain.ParentConnectionStateConnected,
		InstanceID:     "instance-1",
		DisplayName:    "child",
		ParentURL:      "https://parent:7445",
		LastReportTime: &now,
		Organizations: []domain.ParentConnectionOrganization{
			{ID: "org-a", DisplayName: "Org A", Status: "Reported"},
		},
		RefusedItemCount: 1,
		RefusedItems: []domain.ParentConnectionRefusedItem{
			{Fingerprint: "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", Name: "edge-1", Organization: "org-a", Reason: "NotGranted"},
		},
	}, domain.StatusOK())
	handler := &TransportHandler{parentconnection: service, converter: convertv1beta1.NewConverter()}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/parentconnection", nil)

	handler.GetParentConnection(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	var body apiv1beta1.ParentConnection
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	require.Equal(t, apiv1beta1.ParentConnectionStateConnected, body.State)
	require.Equal(t, "instance-1", *body.InstanceId)
	require.Equal(t, "child", *body.DisplayName)
	require.Equal(t, "https://parent:7445", *body.ParentUrl)
	require.Equal(t, int32(1), body.RefusedItemCount)
	require.Len(t, body.Organizations, 1)
	require.Equal(t, "org-a", body.Organizations[0].Id)
	require.Len(t, body.RefusedItems, 1)
	require.Equal(t, "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", body.RefusedItems[0].Fingerprint)
	require.Equal(t, "edge-1", body.RefusedItems[0].Name)
	require.Equal(t, "org-a", body.RefusedItems[0].Organization)
	require.Equal(t, "NotGranted", body.RefusedItems[0].Reason)
}

func TestGetParentConnectionReturnsServiceError(t *testing.T) {
	service := instanceservice.NewMockService(gomock.NewController(t))
	service.EXPECT().GetParentConnection(gomock.Any()).Return(nil, domain.StatusForbidden("denied"))
	handler := &TransportHandler{parentconnection: service, converter: convertv1beta1.NewConverter()}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/parentconnection", nil)

	handler.GetParentConnection(response, request)

	require.Equal(t, http.StatusForbidden, response.Code)
}
