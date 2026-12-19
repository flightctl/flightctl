package organization

import (
	"context"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// fakeOrganizationStore is a small in-memory implementation of internal/store/organization.Store.
type fakeOrganizationStore struct {
	organizations []*model.Organization
	upsertResult  *organizationstore.UpsertManyResult
	err           error
}

func (f *fakeOrganizationStore) InitialMigration(ctx context.Context) error { return f.err }

func (f *fakeOrganizationStore) Create(ctx context.Context, org *model.Organization) (*model.Organization, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.organizations = append(f.organizations, org)
	return org, nil
}

func (f *fakeOrganizationStore) UpsertMany(ctx context.Context, orgs []*model.Organization) (organizationstore.UpsertManyResult, error) {
	if f.err != nil {
		return organizationstore.UpsertManyResult{}, f.err
	}
	if f.upsertResult != nil {
		return *f.upsertResult, nil
	}
	f.organizations = append(f.organizations, orgs...)
	return organizationstore.UpsertManyResult{Organizations: orgs}, nil
}

func (f *fakeOrganizationStore) List(ctx context.Context, listParams store.ListParams) ([]*model.Organization, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.organizations, nil
}

func (f *fakeOrganizationStore) ListByExternalIDs(ctx context.Context, externalIDs []string) ([]*model.Organization, error) {
	if f.err != nil {
		return nil, f.err
	}
	wanted := make(map[string]struct{}, len(externalIDs))
	for _, id := range externalIDs {
		wanted[id] = struct{}{}
	}
	var out []*model.Organization
	for _, org := range f.organizations {
		if _, ok := wanted[org.ExternalID]; ok {
			out = append(out, org)
		}
	}
	return out, nil
}

func (f *fakeOrganizationStore) ListByIDs(ctx context.Context, ids []string) ([]*model.Organization, error) {
	if f.err != nil {
		return nil, f.err
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	var out []*model.Organization
	for _, org := range f.organizations {
		if _, ok := wanted[org.ID.String()]; ok {
			out = append(out, org)
		}
	}
	return out, nil
}

func (f *fakeOrganizationStore) GetByID(ctx context.Context, id uuid.UUID) (*model.Organization, error) {
	return nil, nil
}

func newTestHandler(orgs []*model.Organization) (*ServiceHandler, *fakeOrganizationStore) {
	fakeStore := &fakeOrganizationStore{organizations: orgs}
	return NewServiceHandler(fakeStore), fakeStore
}

func createTestOrganizationModel(id uuid.UUID, externalID string, displayName string) *model.Organization {
	return &model.Organization{
		ID:          id,
		ExternalID:  externalID,
		DisplayName: displayName,
	}
}

func createExpectedAPIOrganization(id uuid.UUID, displayName string, externalID string) domain.Organization {
	name := id.String()
	return domain.Organization{
		ApiVersion: organizationApiVersion,
		Kind:       domain.OrganizationKind,
		Metadata:   domain.ObjectMeta{Name: &name},
		Spec: &domain.OrganizationSpec{
			ExternalId:  &externalID,
			DisplayName: &displayName,
		},
	}
}

func TestListAllOrganizations_EmptyResult(t *testing.T) {
	handler, _ := newTestHandler([]*model.Organization{})

	result, status := handler.ListAllOrganizations(context.Background(), domain.ListOrganizationsParams{})

	require.Equal(t, domain.StatusOK(), status)
	require.NotNil(t, result)
	require.Equal(t, organizationApiVersion, result.ApiVersion)
	require.Equal(t, domain.OrganizationListKind, result.Kind)
	require.Empty(t, result.Items)
	require.Equal(t, domain.ListMeta{}, result.Metadata)
}

func TestListAllOrganizations_SingleOrganization(t *testing.T) {
	orgID := uuid.New()
	defaultOrg := createTestOrganizationModel(orgID, "default-external-id", "Default")
	handler, _ := newTestHandler([]*model.Organization{defaultOrg})

	expectedOrg := createExpectedAPIOrganization(orgID, "Default", "default-external-id")

	result, status := handler.ListAllOrganizations(context.Background(), domain.ListOrganizationsParams{})

	require.Equal(t, domain.StatusOK(), status)
	require.NotNil(t, result)
	require.Equal(t, organizationApiVersion, result.ApiVersion)
	require.Equal(t, domain.OrganizationListKind, result.Kind)
	require.Len(t, result.Items, 1)
	require.Equal(t, expectedOrg, result.Items[0])
	require.Equal(t, domain.ListMeta{}, result.Metadata)
}

func TestListAllOrganizations_MultipleOrganizations(t *testing.T) {
	orgID1 := uuid.New()
	orgID2 := uuid.New()

	org1 := createTestOrganizationModel(orgID1, "external-id-1", "Organization One")
	org2 := createTestOrganizationModel(orgID2, "external-id-2", "Organization Two")

	handler, _ := newTestHandler([]*model.Organization{org1, org2})

	expectedOrg1 := createExpectedAPIOrganization(orgID1, "Organization One", "external-id-1")
	expectedOrg2 := createExpectedAPIOrganization(orgID2, "Organization Two", "external-id-2")

	result, status := handler.ListAllOrganizations(context.Background(), domain.ListOrganizationsParams{})

	require.Equal(t, domain.StatusOK(), status)
	require.NotNil(t, result)
	require.Equal(t, organizationApiVersion, result.ApiVersion)
	require.Equal(t, domain.OrganizationListKind, result.Kind)
	require.Len(t, result.Items, 2)

	require.Contains(t, result.Items, expectedOrg1)
	require.Contains(t, result.Items, expectedOrg2)
	require.Equal(t, domain.ListMeta{}, result.Metadata)
}

func TestListAllOrganizations_StoreError(t *testing.T) {
	handler, fakeStore := newTestHandler(nil)
	fakeStore.err = errors.New("database connection failed")

	result, status := handler.ListAllOrganizations(context.Background(), domain.ListOrganizationsParams{})

	require.Nil(t, result)
	require.NotEqual(t, domain.StatusOK(), status)
	require.Contains(t, status.Message, "database connection failed")
}

func TestListAllOrganizations_ResourceNotFoundError(t *testing.T) {
	handler, fakeStore := newTestHandler(nil)
	fakeStore.err = flterrors.ErrResourceNotFound

	result, status := handler.ListAllOrganizations(context.Background(), domain.ListOrganizationsParams{})

	require.Nil(t, result)
	require.Equal(t, int32(404), status.Code)
	require.Contains(t, status.Message, domain.OrganizationKind)
}

func TestListOrganizations_WithAuthFiltering(t *testing.T) {
	// Create three orgs ordered by ID: U1 (unauthorized), U2 and U3 (authorized)
	u1 := uuid.MustParse("00000000-0000-0000-0000-000000000011")
	u2 := uuid.MustParse("00000000-0000-0000-0000-000000000022")
	u3 := uuid.MustParse("00000000-0000-0000-0000-000000000033")

	org1 := createTestOrganizationModel(u1, "ext-11", "Org-11")
	org2 := createTestOrganizationModel(u2, "ext-22", "Org-22")
	org3 := createTestOrganizationModel(u3, "ext-33", "Org-33")
	handler, _ := newTestHandler([]*model.Organization{org1, org2, org3})

	// Build external request context with mapped identity (non-internal)
	// Create MappedIdentity with only org2 and org3 (authorized orgs)
	mappedIdentity := identity.NewMappedIdentity(
		"tester",
		"uid-1",
		[]*model.Organization{org2, org3},
		map[string][]string{},
		false,
		nil,
	)
	ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mappedIdentity)

	// Expect both authorized orgs (U2 and U3) to be returned
	result, status := handler.ListOrganizations(ctx, domain.ListOrganizationsParams{})
	require.Equal(t, domain.StatusOK(), status)
	require.NotNil(t, result)
	require.Len(t, result.Items, 2)
	require.Equal(t, domain.ListMeta{}, result.Metadata)

	expectedOrg2 := createExpectedAPIOrganization(u2, "Org-22", "ext-22")
	expectedOrg3 := createExpectedAPIOrganization(u3, "Org-33", "ext-33")
	require.Contains(t, result.Items, expectedOrg2)
	require.Contains(t, result.Items, expectedOrg3)
}

func TestListOrganizations_FieldSelectorFiltersAuthorizedOrgs(t *testing.T) {
	u2 := uuid.MustParse("00000000-0000-0000-0000-000000000022")
	u3 := uuid.MustParse("00000000-0000-0000-0000-000000000033")

	org2 := createTestOrganizationModel(u2, "ext-22", "Org-22")
	org3 := createTestOrganizationModel(u3, "ext-33", "Org-33")
	handler, _ := newTestHandler(nil)

	mappedIdentity := identity.NewMappedIdentity(
		"tester",
		"uid-1",
		[]*model.Organization{org2, org3},
		map[string][]string{},
		false,
		nil,
	)
	ctx := context.WithValue(context.Background(), consts.MappedIdentityCtxKey, mappedIdentity)

	selector := u2.String()
	result, status := handler.ListOrganizations(ctx, domain.ListOrganizationsParams{FieldSelector: &selector})
	require.Equal(t, domain.StatusOK(), status)
	require.Len(t, result.Items, 1)
	require.Equal(t, createExpectedAPIOrganization(u2, "Org-22", "ext-22"), result.Items[0])
}

func TestUpsertMany(t *testing.T) {
	t.Run("When the store succeeds it should return the upserted organizations", func(t *testing.T) {
		h, fakeStore := newTestHandler(nil)
		org := createTestOrganizationModel(uuid.New(), "ext-1", "Org-1")

		got, err := h.UpsertMany(context.Background(), []*model.Organization{org})
		require.NoError(t, err)
		require.Equal(t, []*model.Organization{org}, got)
		require.Equal(t, []*model.Organization{org}, fakeStore.organizations)
	})

	t.Run("When the store fails it should return the error", func(t *testing.T) {
		h, fakeStore := newTestHandler(nil)
		fakeStore.err = errors.New("upsert failed")

		_, err := h.UpsertMany(context.Background(), []*model.Organization{})
		require.EqualError(t, err, "upsert failed")
	})
}

type recordingOrganizationPublisher struct {
	ids    []uuid.UUID
	failID uuid.UUID
}

func (p *recordingOrganizationPublisher) PublishOrganizationCreated(_ context.Context, id uuid.UUID) error {
	p.ids = append(p.ids, id)
	if id == p.failID {
		return errors.New("private queue diagnostic")
	}
	return nil
}

func TestUpsertManyPublishesCommittedInserts(t *testing.T) {
	existing := createTestOrganizationModel(uuid.New(), "existing", "Existing")
	first := createTestOrganizationModel(uuid.New(), "first", "First")
	second := createTestOrganizationModel(uuid.New(), "second", "Second")
	storeErr := errors.New("commit failed")
	tests := []struct {
		name     string
		rows     []*model.Organization
		inserted []uuid.UUID
		storeErr error
		failID   uuid.UUID
	}{
		{name: "When new and existing rows are returned it should publish only new IDs", rows: []*model.Organization{existing, first}, inserted: []uuid.UUID{first.ID}},
		{name: "When only an existing row is returned it should publish nothing", rows: []*model.Organization{existing}},
		{name: "When the batch is empty it should publish nothing"},
		{name: "When the commit fails it should publish nothing", storeErr: storeErr},
		{name: "When enqueue fails it should still publish later IDs and return all rows", rows: []*model.Organization{first, second}, inserted: []uuid.UUID{first.ID, second.ID}, failID: first.ID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log, hook := logtest.NewNullLogger()
			publisher := &recordingOrganizationPublisher{failID: tt.failID}
			fake := &fakeOrganizationStore{
				upsertResult: &organizationstore.UpsertManyResult{Organizations: tt.rows, InsertedIDs: tt.inserted},
				err:          tt.storeErr,
			}
			h := NewServiceHandler(fake, WithOrganizationCreatedPublisher(publisher, log))
			got, err := h.UpsertMany(t.Context(), tt.rows)
			if tt.storeErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.storeErr)
			}
			require.Equal(t, tt.rows, got)
			require.Equal(t, tt.inserted, publisher.ids)
			if tt.failID == uuid.Nil {
				require.Empty(t, hook.AllEntries())
				return
			}
			require.Len(t, hook.AllEntries(), 1)
			entry := hook.LastEntry()
			require.Equal(t, logrus.WarnLevel, entry.Level)
			require.Equal(t, tt.failID, entry.Data["orgId"])
			line, err := entry.String()
			require.NoError(t, err)
			require.NotContains(t, line, "private queue diagnostic")
		})
	}
}

func TestListByIDs(t *testing.T) {
	t.Run("When matching IDs exist it should return those organizations", func(t *testing.T) {
		org1 := createTestOrganizationModel(uuid.New(), "ext-1", "Org-1")
		org2 := createTestOrganizationModel(uuid.New(), "ext-2", "Org-2")
		h, _ := newTestHandler([]*model.Organization{org1, org2})

		got, err := h.ListByIDs(context.Background(), []string{org1.ID.String()})
		require.NoError(t, err)
		require.Equal(t, []*model.Organization{org1}, got)
	})

	t.Run("When the store fails it should return the error", func(t *testing.T) {
		h, fakeStore := newTestHandler(nil)
		fakeStore.err = errors.New("list failed")

		_, err := h.ListByIDs(context.Background(), []string{uuid.New().String()})
		require.EqualError(t, err, "list failed")
	})
}

func TestListByExternalIDs(t *testing.T) {
	t.Run("When matching external IDs exist it should return those organizations", func(t *testing.T) {
		org1 := createTestOrganizationModel(uuid.New(), "ext-1", "Org-1")
		org2 := createTestOrganizationModel(uuid.New(), "ext-2", "Org-2")
		h, _ := newTestHandler([]*model.Organization{org1, org2})

		got, err := h.ListByExternalIDs(context.Background(), []string{"ext-2"})
		require.NoError(t, err)
		require.Equal(t, []*model.Organization{org2}, got)
	})

	t.Run("When the store fails it should return the error", func(t *testing.T) {
		h, fakeStore := newTestHandler(nil)
		fakeStore.err = errors.New("list failed")

		_, err := h.ListByExternalIDs(context.Background(), []string{"ext-1"})
		require.EqualError(t, err, "list failed")
	})
}

func TestList(t *testing.T) {
	t.Run("When organizations exist it should return them", func(t *testing.T) {
		org := createTestOrganizationModel(uuid.New(), "ext-1", "Org-1")
		h, _ := newTestHandler([]*model.Organization{org})

		got, err := h.List(context.Background(), store.ListParams{})
		require.NoError(t, err)
		require.Equal(t, []*model.Organization{org}, got)
	})

	t.Run("When the store fails it should return the error", func(t *testing.T) {
		h, fakeStore := newTestHandler(nil)
		fakeStore.err = errors.New("list failed")

		_, err := h.List(context.Background(), store.ListParams{})
		require.EqualError(t, err, "list failed")
	})
}
