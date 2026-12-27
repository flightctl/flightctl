package instance

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/contextutil"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/instance/reporter"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/google/uuid"
)

type ServiceHandler struct {
	store instancestore.Store
	now   func() time.Time
}

func NewServiceHandler(store instancestore.Store) *ServiceHandler {
	return &ServiceHandler{store: store, now: time.Now}
}

var _ Service = (*ServiceHandler)(nil)

func (h *ServiceHandler) GetParentConnection(ctx context.Context) (*domain.ParentConnection, domain.Status) {
	mappedIdentity, ok := contextutil.GetMappedIdentityFromContext(ctx)
	if !ok {
		return nil, domain.StatusForbidden("an authenticated identity is required to read the parent connection")
	}

	state, err := h.store.GetExportState(ctx)
	if err != nil {
		return nil, domain.StatusInternalServerError(err.Error())
	}

	connection := &domain.ParentConnection{
		State:         reporter.DeriveConnectionState(state, h.now()),
		Organizations: []domain.ParentConnectionOrganization{},
		RefusedItems:  []domain.ParentConnectionRefusedItem{},
	}
	if state == nil {
		return connection, domain.StatusOK()
	}

	if state.InstanceID != uuid.Nil {
		connection.InstanceID = state.InstanceID.String()
	}
	connection.DisplayName = state.DisplayName
	connection.ParentURL = state.ParentURL
	connection.LastReportTime = state.LastReportTime
	connection.CertificateExpirationTime = state.CertificateExpirationTime
	connection.RefusedItemCount = state.RefusedItemCount
	if state.Organizations.Data != nil {
		connection.Organizations = filterOrganizations(state.Organizations.Data, mappedIdentity)
	}
	if state.RefusedItems.Data != nil {
		connection.RefusedItems = state.RefusedItems.Data
	}
	if state.LastErrorTime != nil || state.LastErrorReason != "" || state.LastErrorMessage != "" {
		connection.LastError = &domain.ParentConnectionError{
			Reason:  state.LastErrorReason,
			Message: state.LastErrorMessage,
		}
		if state.LastErrorTime != nil {
			connection.LastError.Time = *state.LastErrorTime
		}
	}
	return connection, domain.StatusOK()
}

func filterOrganizations(organizations []domain.ParentConnectionOrganization, mappedIdentity *identity.MappedIdentity) []domain.ParentConnectionOrganization {
	if mappedIdentity.IsSuperAdmin() {
		return organizations
	}
	allowed := make(map[string]struct{}, len(mappedIdentity.Organizations))
	for _, organization := range mappedIdentity.Organizations {
		allowed[organization.ID.String()] = struct{}{}
	}
	filtered := make([]domain.ParentConnectionOrganization, 0, len(organizations))
	for _, organization := range organizations {
		if _, ok := allowed[organization.ID]; ok {
			filtered = append(filtered, organization)
		}
	}
	return filtered
}
