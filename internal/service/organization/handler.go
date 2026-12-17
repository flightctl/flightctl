package organization

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	authcommon "github.com/flightctl/flightctl/internal/auth/common"
	"github.com/flightctl/flightctl/internal/contextutil"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

var organizationApiVersion = fmt.Sprintf("%s/%s", domain.APIGroup, domain.OrganizationAPIVersion)

type ServiceHandler struct {
	store     organizationstore.Store
	publisher worker_client.OrganizationCreatedPublisher
	log       logrus.FieldLogger
}

type Option func(*ServiceHandler)

func WithOrganizationCreatedPublisher(publisher worker_client.OrganizationCreatedPublisher, log logrus.FieldLogger) Option {
	return func(h *ServiceHandler) {
		h.publisher = publisher
		h.log = log
	}
}

// NewServiceHandler creates a new organization ServiceHandler instance.
func NewServiceHandler(store organizationstore.Store, opts ...Option) *ServiceHandler {
	h := &ServiceHandler{store: store}
	for _, option := range opts {
		option(h)
	}
	return h
}

var _ Service = (*ServiceHandler)(nil)

// organizationModelToAPI converts a model.Organization to domain.Organization
func organizationModelToAPI(org *model.Organization) domain.Organization {
	name := org.ID.String()
	return domain.Organization{
		ApiVersion: organizationApiVersion,
		Kind:       domain.OrganizationKind,
		Metadata:   domain.ObjectMeta{Name: &name},
		Spec: &domain.OrganizationSpec{
			ExternalId:  &org.ExternalID,
			DisplayName: &org.DisplayName,
		},
	}
}

// ListOrganizations returns the organizations the caller's mapped identity belongs to.
func (h *ServiceHandler) ListOrganizations(ctx context.Context, params domain.ListOrganizationsParams) (*domain.OrganizationList, domain.Status) {
	userOrgs, err := h.listUserOrganizations(ctx)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.OrganizationKind, nil)
	}

	if params.FieldSelector == nil || *params.FieldSelector == "" {
		return buildAuthorizedOrganizationList(ctx, userOrgs), domain.StatusOK()
	}

	allowedIDs := parseFieldSelectorForOrgIDs(*params.FieldSelector)
	filtered := make([]*model.Organization, 0, len(userOrgs))
	for _, userOrg := range userOrgs {
		if _, exists := allowedIDs[userOrg.ID]; exists {
			filtered = append(filtered, userOrg)
		}
	}
	return buildAuthorizedOrganizationList(ctx, filtered), domain.StatusOK()
}

// buildAuthorizedOrganizationList projects request identity metadata only after
// membership and field-selector filtering. It never enriches stored organizations.
func buildAuthorizedOrganizationList(ctx context.Context, orgs []*model.Organization) *domain.OrganizationList {
	result := buildOrganizationList(orgs)
	authIdentity, err := authcommon.GetIdentity(ctx)
	if err != nil || authIdentity.GetIssuer() == nil || !authIdentity.GetIssuer().IsAAP() {
		return result
	}
	aapIdentity, ok := authIdentity.(authcommon.AAPOrganizationIdentity)
	if !ok {
		return result
	}
	for i, org := range orgs {
		if id, found := aapIdentity.GetAAPOrganizationID(org.ExternalID); found && id > 0 {
			originalID := strconv.FormatInt(id, 10)
			result.Items[i].Spec.OriginalExternalId = &originalID
		}
	}
	return result
}

// ListAllOrganizations returns every organization in the system, bypassing identity-based scoping.
// It is intended for trusted internal callers (workers, periodic tasks, alert exporter) that need
// a system-wide view rather than the requesting identity's own organizations.
func (h *ServiceHandler) ListAllOrganizations(ctx context.Context, params domain.ListOrganizationsParams) (*domain.OrganizationList, domain.Status) {
	listParams, status := common.PrepareListParams(nil, nil, params.FieldSelector, nil)
	if status.Code != http.StatusOK {
		return nil, status
	}

	orgs, err := h.store.List(ctx, *listParams)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.OrganizationKind, nil)
	}

	return buildOrganizationList(orgs), domain.StatusOK()
}

func buildOrganizationList(orgs []*model.Organization) *domain.OrganizationList {
	apiOrgs := make([]domain.Organization, len(orgs))
	for i, org := range orgs {
		apiOrgs[i] = organizationModelToAPI(org)
	}

	return &domain.OrganizationList{
		Items:      apiOrgs,
		ApiVersion: organizationApiVersion,
		Kind:       domain.OrganizationListKind,
		Metadata:   domain.ListMeta{},
	}
}

func (h *ServiceHandler) listUserOrganizations(ctx context.Context) ([]*model.Organization, error) {
	// Get mapped identity from context (set by identity mapping middleware)
	mappedIdentity, ok := contextutil.GetMappedIdentityFromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("no mapped identity found in context")
	}

	return mappedIdentity.Organizations, nil
}

func (h *ServiceHandler) UpsertMany(ctx context.Context, orgs []*model.Organization) ([]*model.Organization, error) {
	result, err := h.store.UpsertMany(ctx, orgs)
	if err != nil {
		return nil, err
	}
	if h.publisher != nil {
		for _, id := range result.InsertedIDs {
			if err := h.publisher.PublishOrganizationCreated(ctx, id); err != nil {
				h.log.WithField("orgId", id).Warn("Could not publish organization creation to the worker queue")
			}
		}
	}
	return result.Organizations, nil
}

func (h *ServiceHandler) ListByIDs(ctx context.Context, ids []string) ([]*model.Organization, error) {
	return h.store.ListByIDs(ctx, ids)
}

func (h *ServiceHandler) ListByExternalIDs(ctx context.Context, externalIDs []string) ([]*model.Organization, error) {
	return h.store.ListByExternalIDs(ctx, externalIDs)
}

func (h *ServiceHandler) List(ctx context.Context, listParams store.ListParams) ([]*model.Organization, error) {
	return h.store.List(ctx, listParams)
}

func parseFieldSelectorForOrgIDs(selectorStr string) map[uuid.UUID]struct{} {
	selectorRegex := regexp.MustCompile(`["']?([0-9a-fA-F-]{36})["']?`)

	allowedIDs := make(map[uuid.UUID]struct{})
	matches := selectorRegex.FindAllStringSubmatch(selectorStr, -1)

	for _, match := range matches {
		if id, err := uuid.Parse(match[1]); err == nil {
			allowedIDs[id] = struct{}{}
		}
	}
	return allowedIDs
}
