package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/identity"
	orgmodel "github.com/flightctl/flightctl/internal/org/model"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestGetParentConnection(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	orgAID := uuid.New()
	orgBID := uuid.New()
	lastReport := now.Add(-time.Minute)
	staleReport := now.Add(-10 * time.Minute)
	errorTime := now.Add(-30 * time.Second)

	tests := []struct {
		name     string
		state    *model.InstanceExportState
		identity *identity.MappedIdentity
		assert   func(t *testing.T, connection *domain.ParentConnection)
	}{
		{
			name:     "When no state exists it should return NotConfigured",
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStateNotConfigured, connection.State)
				require.Empty(t, connection.Organizations)
				require.Empty(t, connection.RefusedItems)
			},
		},
		{
			name: "When registration is pending it should return Pending without a report time",
			state: &model.InstanceExportState{
				Configured: true,
				State:      domain.ParentConnectionStatePending,
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStatePending, connection.State)
				require.Nil(t, connection.LastReportTime)
			},
		},
		{
			name: "When registration was rejected it should return the reason",
			state: &model.InstanceExportState{
				Configured:       true,
				State:            domain.ParentConnectionStateRejected,
				LastErrorTime:    &errorTime,
				LastErrorReason:  "NotApproved",
				LastErrorMessage: "NotApproved",
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStateRejected, connection.State)
				require.NotNil(t, connection.LastError)
				require.Equal(t, "NotApproved", connection.LastError.Reason)
			},
		},
		{
			name: "When the last acknowledgement is recent it should return Connected",
			state: &model.InstanceExportState{
				Configured:            true,
				State:                 domain.ParentConnectionStateConnected,
				InstanceID:            uuid.New(),
				DisplayName:           "child",
				ParentURL:             "https://parent:7445",
				ReportIntervalSeconds: 300,
				LastReportTime:        &lastReport,
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStateConnected, connection.State)
				require.Equal(t, "child", connection.DisplayName)
				require.Equal(t, "https://parent:7445", connection.ParentURL)
				require.NotNil(t, connection.LastReportTime)
			},
		},
		{
			name: "When the last acknowledgement is stale it should return Disconnected",
			state: &model.InstanceExportState{
				Configured:            true,
				State:                 domain.ParentConnectionStateConnected,
				ReportIntervalSeconds: 60,
				LastReportTime:        &staleReport,
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStateDisconnected, connection.State)
			},
		},
		{
			name: "When the reporter recorded a terminal disconnect it should preserve it",
			state: &model.InstanceExportState{
				Configured:            true,
				State:                 domain.ParentConnectionStateDisconnected,
				ReportIntervalSeconds: 300,
				LastReportTime:        &lastReport,
				LastErrorTime:         &errorTime,
				LastErrorReason:       "CertificateExpired",
				LastErrorMessage:      "instance certificate expired",
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Equal(t, domain.ParentConnectionStateDisconnected, connection.State)
				require.Equal(t, "CertificateExpired", connection.LastError.Reason)
			},
		},
		{
			name: "When the caller is an organization administrator it should return only administered organizations",
			state: &model.InstanceExportState{
				Configured: true,
				State:      domain.ParentConnectionStateConnected,
				Organizations: model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{
					{ID: orgAID.String(), DisplayName: "Org A", Status: "Reported"},
					{ID: orgBID.String(), DisplayName: "Org B", Status: "NotAccepted"},
				}},
				RefusedItemCount: 2,
				RefusedItems: model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: []domain.ParentConnectionRefusedItem{
					{Fingerprint: "fingerprint-a", Name: "edge-a", Organization: orgAID.String(), Reason: "NotGranted"},
					{Fingerprint: "fingerprint-b", Name: "edge-b", Organization: orgBID.String(), Reason: "NotGranted"},
				}},
			},
			identity: identity.NewMappedIdentity(
				"org-admin",
				"uid",
				[]*orgmodel.Organization{{ID: orgAID}, {ID: orgBID}},
				map[string][]string{
					orgAID.String(): {domain.RoleOrgAdmin},
					orgBID.String(): {domain.RoleViewer},
				},
				false,
				nil,
			),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Len(t, connection.Organizations, 1)
				require.Equal(t, orgAID.String(), connection.Organizations[0].ID)
				require.Equal(t, 1, connection.RefusedItemCount)
				require.Len(t, connection.RefusedItems, 1)
				require.Equal(t, "fingerprint-a", connection.RefusedItems[0].Fingerprint)
				require.Equal(t, "edge-a", connection.RefusedItems[0].Name)
				require.Equal(t, orgAID.String(), connection.RefusedItems[0].Organization)
				require.Equal(t, "NotGranted", connection.RefusedItems[0].Reason)
			},
		},
		{
			name: "When the caller is a global administrator it should return all organizations",
			state: &model.InstanceExportState{
				Configured: true,
				State:      domain.ParentConnectionStateConnected,
				Organizations: model.JSONField[[]domain.ParentConnectionOrganization]{Data: []domain.ParentConnectionOrganization{
					{ID: orgAID.String(), DisplayName: "Org A", Status: "Reported"},
					{ID: orgBID.String(), DisplayName: "Org B", Status: "NotAccepted"},
				}},
			},
			identity: adminIdentity(),
			assert: func(t *testing.T, connection *domain.ParentConnection) {
				require.Len(t, connection.Organizations, 2)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewServiceHandler(&fakeInstanceStore{state: tt.state})
			handler.now = func() time.Time { return now }
			ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, tt.identity)

			connection, status := handler.GetParentConnection(ctx)
			require.Equal(t, int32(200), status.Code)
			require.NotNil(t, connection)
			tt.assert(t, connection)
		})
	}
}

func TestGetParentConnectionRequiresIdentity(t *testing.T) {
	handler := NewServiceHandler(&fakeInstanceStore{})

	connection, status := handler.GetParentConnection(context.Background())

	require.Nil(t, connection)
	require.Equal(t, int32(403), status.Code)
}

func TestGetParentConnectionReturnsStoreErrors(t *testing.T) {
	handler := NewServiceHandler(&fakeInstanceStore{err: errors.New("database unavailable")})
	ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, adminIdentity())

	connection, status := handler.GetParentConnection(ctx)

	require.Nil(t, connection)
	require.Equal(t, int32(500), status.Code)
}

func adminIdentity() *identity.MappedIdentity {
	return identity.NewMappedIdentity("admin", "uid-admin", nil, nil, true, nil)
}

type fakeInstanceStore struct {
	state *model.InstanceExportState
	err   error
}

func (f *fakeInstanceStore) InitialMigration(ctx context.Context) error { return nil }
func (f *fakeInstanceStore) GetIdentity(ctx context.Context) (*model.InstanceIdentity, error) {
	return nil, nil
}
func (f *fakeInstanceStore) CreateIdentity(ctx context.Context, identity *model.InstanceIdentity) error {
	return nil
}
func (f *fakeInstanceStore) UpdateIdentityCertificate(ctx context.Context, id int, csr, certificate []byte) error {
	return nil
}
func (f *fakeInstanceStore) GetExportState(ctx context.Context) (*model.InstanceExportState, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.state, nil
}
func (f *fakeInstanceStore) SaveExportState(ctx context.Context, state *model.InstanceExportState) error {
	return nil
}
