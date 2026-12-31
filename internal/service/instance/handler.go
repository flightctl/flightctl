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

	allowedOrganizations, allOrganizations := allowedOrganizationIDs(mappedIdentity)
	if state.Organizations.Data != nil {
		connection.Organizations = filterOrganizations(state.Organizations.Data, allowedOrganizations, allOrganizations)
	}
	if state.RefusedItems.Data != nil {
		connection.RefusedItems = filterRefusedItems(state.RefusedItems.Data, allowedOrganizations, allOrganizations)
	}
	if !allOrganizations {
		connection.RefusedItemCount = len(connection.RefusedItems)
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

func allowedOrganizationIDs(mappedIdentity *identity.MappedIdentity) (map[string]struct{}, bool) {
	if mappedIdentity.IsSuperAdmin() {
		return nil, true
	}
	allowed := make(map[string]struct{})
	for organizationID, roles := range mappedIdentity.OrgRoles {
		for _, role := range roles {
			if role == domain.RoleOrgAdmin {
				allowed[organizationID] = struct{}{}
				break
			}
		}
	}
	return allowed, false
}

func filterOrganizations(organizations []domain.ParentConnectionOrganization, allowed map[string]struct{}, all bool) []domain.ParentConnectionOrganization {
	if all {
		return organizations
	}
	filtered := make([]domain.ParentConnectionOrganization, 0, len(organizations))
	for _, organization := range organizations {
		if _, ok := allowed[organization.ID]; ok {
			filtered = append(filtered, organization)
		}
	}
	return filtered
}

func filterRefusedItems(items []domain.ParentConnectionRefusedItem, allowed map[string]struct{}, all bool) []domain.ParentConnectionRefusedItem {
	if all {
		return items
	}
	filtered := make([]domain.ParentConnectionRefusedItem, 0, len(items))
	for _, item := range items {
		if _, ok := allowed[item.Organization]; ok {
			filtered = append(filtered, item)
		}
	}
	return filtered
}
