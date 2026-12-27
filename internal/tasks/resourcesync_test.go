package tasks

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1alpha1"
	"github.com/flightctl/flightctl/internal/domain"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestResourceSync_GetRepositoryAndValidateAccess_NilResourceSync(t *testing.T) {
	// Create a minimal ResourceSync instance with nil dependencies
	log := logrus.New()

	resourceSync := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	// Test with nil ResourceSync
	testOrgId := uuid.New()
	repo, err := resourceSync.GetRepositoryAndValidateAccess(context.Background(), testOrgId, nil)

	assert.Error(t, err)
	assert.Nil(t, repo)
	assert.Contains(t, err.Error(), "ResourceSync is nil")
}

func TestResourceSync_ParseFleetsFromResources_ValidResources(t *testing.T) {
	// Create a minimal ResourceSync instance with nil dependencies
	log := logrus.New()

	resourceSync := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	// Create valid resources
	resources := []GenericResourceMap{
		{
			"kind": domain.FleetKind,
			"metadata": map[string]interface{}{
				"name": "test-fleet",
			},
			"spec": map[string]interface{}{
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": map[string]interface{}{
							"environment": "test",
						},
					},
					"spec": map[string]interface{}{
						"os": map[string]interface{}{
							"image": "quay.io/test/os:latest",
						},
					},
				},
			},
		},
	}

	// Test parsing
	fleets, err := resourceSync.ParseFleetsFromResources(resources, "test-resourcesync")

	assert.NoError(t, err)
	assert.NotNil(t, fleets)
	assert.Len(t, fleets, 1)
	assert.Equal(t, "test-fleet", *fleets[0].Metadata.Name)
}

func TestResourceSync_ParseFleetsFromResources_SkipsNonFleetKinds(t *testing.T) {
	// Create a minimal ResourceSync instance with nil dependencies
	log := logrus.New()

	resourceSync := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	// Create resources with non-Fleet kinds -- these should be silently skipped
	resources := []GenericResourceMap{
		{
			"kind": "InvalidKind",
			"metadata": map[string]interface{}{
				"name": "test-fleet",
			},
		},
	}

	// Test parsing -- non-Fleet kinds are skipped, not errored
	fleets, err := resourceSync.ParseFleetsFromResources(resources, "test-resourcesync")

	assert.NoError(t, err)
	assert.Empty(t, fleets)
}

func TestRemoveIgnoredFields_NoIgnoredFields(t *testing.T) {
	// Test with no ignored fields
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
			"labels": map[string]interface{}{
				"environment": "test",
			},
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"app": "test-app",
					},
				},
			},
		},
	}

	result := RemoveIgnoredFields(resource, nil)

	// Should return the same resource unchanged
	assert.Equal(t, resource, result)
	assert.Equal(t, "test-fleet", result["metadata"].(map[string]interface{})["name"])
	assert.Equal(t, "test", result["metadata"].(map[string]interface{})["labels"].(map[string]interface{})["environment"])
}

func TestRemoveIgnoredFields_RemoveTopLevelField(t *testing.T) {
	// Test removing a top-level field
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"app": "test-app",
					},
				},
			},
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "Ready",
				},
			},
		},
	}

	ignorePaths := []string{"status"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should remove the status field from the result
	assert.NotContains(t, result, "status")
	assert.Contains(t, result, "kind")
	assert.Contains(t, result, "metadata")
	assert.Contains(t, result, "spec")

	// The original resource should also be modified since the function modifies in place
	assert.NotContains(t, resource, "status")
}

func TestRemoveIgnoredFields_RemoveNestedField(t *testing.T) {
	// Test removing a nested field
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
			"labels": map[string]interface{}{
				"environment": "test",
				"app":         "test-app",
			},
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"app": "test-app",
					},
				},
			},
		},
	}

	ignorePaths := []string{"metadata/labels/environment"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should remove the nested environment label from the result
	metadata := result["metadata"].(map[string]interface{})
	labels := metadata["labels"].(map[string]interface{})
	assert.NotContains(t, labels, "environment")
	assert.Contains(t, labels, "app")

	// The original resource should also be modified
	originalMetadata := resource["metadata"].(map[string]interface{})
	originalLabels := originalMetadata["labels"].(map[string]interface{})
	assert.NotContains(t, originalLabels, "environment")
}

func TestRemoveIgnoredFields_RemoveMultipleFields(t *testing.T) {
	// Test removing multiple fields
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
			"labels": map[string]interface{}{
				"environment": "test",
			},
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"app": "test-app",
					},
				},
			},
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{
					"type": "Ready",
				},
			},
		},
	}

	ignorePaths := []string{"status", "metadata/labels/environment"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should remove both fields from the result
	assert.NotContains(t, result, "status")
	metadata := result["metadata"].(map[string]interface{})
	labels := metadata["labels"].(map[string]interface{})
	assert.NotContains(t, labels, "environment")

	// The original resource should also be modified
	assert.NotContains(t, resource, "status")
	originalMetadata := resource["metadata"].(map[string]interface{})
	originalLabels := originalMetadata["labels"].(map[string]interface{})
	assert.NotContains(t, originalLabels, "environment")
}

func TestRemoveIgnoredFields_RemoveDeeplyNestedField(t *testing.T) {
	// Test removing a deeply nested field
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{
					"labels": map[string]interface{}{
						"app": "test-app",
					},
				},
				"spec": map[string]interface{}{
					"os": map[string]interface{}{
						"image": "quay.io/test/os:latest",
					},
				},
			},
		},
	}

	ignorePaths := []string{"spec/template/spec/os/image"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should remove the deeply nested image field from the result
	spec := result["spec"].(map[string]interface{})
	template := spec["template"].(map[string]interface{})
	templateSpec := template["spec"].(map[string]interface{})
	os := templateSpec["os"].(map[string]interface{})
	assert.NotContains(t, os, "image")

	// The original resource should also be modified
	originalSpec := resource["spec"].(map[string]interface{})
	originalTemplate := originalSpec["template"].(map[string]interface{})
	originalTemplateSpec := originalTemplate["spec"].(map[string]interface{})
	originalOs := originalTemplateSpec["os"].(map[string]interface{})
	assert.NotContains(t, originalOs, "image")
}

func TestRemoveIgnoredFields_NonExistentField(t *testing.T) {
	// Test removing a field that doesn't exist
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
		},
	}

	ignorePaths := []string{"non/existent/field"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should return the same resource unchanged
	assert.Equal(t, resource, result)
}

func TestRemoveIgnoredFields_EmptyIgnorePaths(t *testing.T) {
	// Test with empty ignore paths
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
		},
	}

	ignorePaths := []string{}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should return the same resource unchanged
	assert.Equal(t, resource, result)
}

func TestRemoveIgnoredFields_WithLeadingSlash(t *testing.T) {
	// Test with ignore paths that have leading slashes
	resource := GenericResourceMap{
		"kind": domain.FleetKind,
		"metadata": map[string]interface{}{
			"name": "test-fleet",
			"labels": map[string]interface{}{
				"environment": "test",
			},
		},
	}

	ignorePaths := []string{"/metadata/labels/environment"}
	result := RemoveIgnoredFields(resource, ignorePaths)

	// Should remove the field (leading slash should be handled) from the result
	metadata := result["metadata"].(map[string]interface{})
	labels := metadata["labels"].(map[string]interface{})
	assert.NotContains(t, labels, "environment")

	// The original resource should also be modified
	originalMetadata := resource["metadata"].(map[string]interface{})
	originalLabels := originalMetadata["labels"].(map[string]interface{})
	assert.NotContains(t, originalLabels, "environment")
}

func TestResourceSync_WithIgnoredFields(t *testing.T) {
	// Test ResourceSync with ignored fields configuration
	log := logrus.New()

	ignorePaths := []string{"metadata/labels/environment", "status"}
	resourceSync := NewResourceSync(nil, nil, nil, nil, log, nil, ignorePaths)

	// Create resources with fields that should be ignored
	resources := []GenericResourceMap{
		{
			"kind": domain.FleetKind,
			"metadata": map[string]interface{}{
				"name": "test-fleet",
				"labels": map[string]interface{}{
					"environment": "test", // This should be removed
					"app":         "test-app",
				},
			},
			"spec": map[string]interface{}{
				"template": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels": map[string]interface{}{
							"app": "test-app",
						},
					},
				},
			},
			"status": map[string]interface{}{ // This should be removed
				"conditions": []interface{}{
					map[string]interface{}{
						"type": "Ready",
					},
				},
			},
		},
	}

	// Test parsing - the ignored fields should be removed during processing
	fleets, err := resourceSync.ParseFleetsFromResources(resources, "test-resourcesync")

	assert.NoError(t, err)
	assert.NotNil(t, fleets)
	assert.Len(t, fleets, 1)
	assert.Equal(t, "test-fleet", *fleets[0].Metadata.Name)

	// The ignored fields should not be present in the resulting fleet
	// Note: We can't directly test this since ParseFleetsFromResources doesn't return the raw GenericResourceMap
	// but the field removal happens in extractResourcesFromFile which is called by parseAndValidateResources
}

func TestFilterByKind(t *testing.T) {
	resources := []GenericResourceMap{
		{"kind": domain.FleetKind, "metadata": map[string]interface{}{"name": "f1"}},
		{"kind": domain.CatalogKind, "metadata": map[string]interface{}{"name": "c1"}},
		{"kind": domain.CatalogItemKind, "metadata": map[string]interface{}{"name": "i1"}},
		{"kind": domain.FleetKind, "metadata": map[string]interface{}{"name": "f2"}},
		{"kind": domain.CatalogItemKind, "metadata": map[string]interface{}{"name": "i2"}},
	}

	fleets := filterByKind(resources, domain.FleetKind)
	assert.Len(t, fleets, 2)

	catalogs := filterByKind(resources, domain.CatalogKind)
	assert.Len(t, catalogs, 1)

	items := filterByKind(resources, domain.CatalogItemKind)
	assert.Len(t, items, 2)

	empty := filterByKind(resources, "NonExistent")
	assert.Len(t, empty, 0)
}

func TestParseCatalogs_Valid(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogKind,
			"metadata": map[string]interface{}{
				"name": "platform-apps",
			},
			"spec": map[string]interface{}{},
		},
	}

	catalogs, err := rs.parseCatalogs(resources)
	assert.NoError(t, err)
	assert.Len(t, catalogs, 1)
	assert.Equal(t, "platform-apps", *catalogs[0].Metadata.Name)
}

func TestParseCatalogs_DuplicateNames(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogKind,
			"metadata":   map[string]interface{}{"name": "dupe"},
			"spec":       map[string]interface{}{},
		},
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogKind,
			"metadata":   map[string]interface{}{"name": "dupe"},
			"spec":       map[string]interface{}{},
		},
	}

	_, err := rs.parseCatalogs(resources)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multiple catalog definitions")
}

func TestParseCatalogs_SkipsNonCatalogKinds(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"kind":     domain.FleetKind,
			"metadata": map[string]interface{}{"name": "a-fleet"},
		},
	}

	catalogs, err := rs.parseCatalogs(resources)
	assert.NoError(t, err)
	assert.Empty(t, catalogs)
}

func TestParseCatalogItems_Valid(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata": map[string]interface{}{
				"name":    "prometheus",
				"catalog": "platform-apps",
			},
			"spec": specToMap(t, domain.CatalogItemSpec{
				Type: domain.CatalogItemTypeQuadlet,
				Artifacts: []domain.CatalogItemArtifact{
					{Type: domain.CatalogItemArtifactTypeContainer, Uri: "quay.io/prometheus/node-exporter"},
				},
				Versions: []domain.CatalogItemVersion{
					{Version: "1.8.2", References: map[v1alpha1.CatalogItemArtifactType]string{"container": "v1.8.2"}, Channels: []string{"stable"}},
				},
			}),
		},
	}

	items, err := rs.parseCatalogItems(resources)
	assert.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, "prometheus", *items[0].Metadata.Name)
	assert.Equal(t, "platform-apps", items[0].Metadata.Catalog)
}

func TestParseCatalogItems_MissingCatalog(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata": map[string]interface{}{
				"name": "prometheus",
				// no catalog field
			},
			"spec": specToMap(t, catalogItemSpecFixture()),
		},
	}

	_, err := rs.parseCatalogItems(resources)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "missing field .metadata.catalog")
}

func TestParseCatalogItems_DuplicateKey(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata":   map[string]interface{}{"name": "prom", "catalog": "apps"},
			"spec":       catalogItemSpecFixture(),
		},
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata":   map[string]interface{}{"name": "prom", "catalog": "apps"},
			"spec":       catalogItemSpecFixture(),
		},
	}

	_, err := rs.parseCatalogItems(resources)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "multiple catalog item definitions")
}

func TestParseCatalogItems_SameNameDifferentCatalog(t *testing.T) {
	log := logrus.New()
	rs := NewResourceSync(nil, nil, nil, nil, log, nil, nil)

	resources := []GenericResourceMap{
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata":   map[string]interface{}{"name": "nginx", "catalog": "catalog-a"},
			"spec":       catalogItemSpecFixture(),
		},
		{
			"apiVersion": "v1alpha1",
			"kind":       domain.CatalogItemKind,
			"metadata":   map[string]interface{}{"name": "nginx", "catalog": "catalog-b"},
			"spec":       catalogItemSpecFixture(),
		},
	}

	items, err := rs.parseCatalogItems(resources)
	assert.NoError(t, err)
	assert.Len(t, items, 2)
}

func TestCatalogsDelta(t *testing.T) {
	owned := []domain.Catalog{
		{Metadata: domain.ObjectMeta{Name: strPtr("keep")}},
		{Metadata: domain.ObjectMeta{Name: strPtr("remove")}},
	}
	newOwned := []*domain.Catalog{
		{Metadata: domain.ObjectMeta{Name: strPtr("keep")}},
		{Metadata: domain.ObjectMeta{Name: strPtr("add")}},
	}

	delta := catalogsDelta(owned, newOwned)
	assert.Equal(t, []string{"remove"}, delta)
}

func TestCatalogItemsDelta(t *testing.T) {
	owned := []domain.CatalogItem{
		{Metadata: domain.CatalogItemMeta{Name: strPtr("keep"), Catalog: "apps"}},
		{Metadata: domain.CatalogItemMeta{Name: strPtr("remove"), Catalog: "apps"}},
	}
	newOwned := []*domain.CatalogItem{
		{Metadata: domain.CatalogItemMeta{Name: strPtr("keep"), Catalog: "apps"}},
		{Metadata: domain.CatalogItemMeta{Name: strPtr("add"), Catalog: "apps"}},
	}

	delta := catalogItemsDelta(owned, newOwned)
	assert.Equal(t, []string{"apps/remove"}, delta)
}

func catalogItemSpecFixture() domain.CatalogItemSpec {
	return domain.CatalogItemSpec{
		Type: domain.CatalogItemTypeQuadlet,
		Artifacts: []domain.CatalogItemArtifact{
			{Type: domain.CatalogItemArtifactTypeContainer, Uri: "quay.io/test/app"},
		},
		Versions: []domain.CatalogItemVersion{
			{Version: "1.0.0", References: map[v1alpha1.CatalogItemArtifactType]string{"container": "v1.0.0"}, Channels: []string{"stable"}},
		},
	}
}

// specToMap marshals a typed spec into map[string]interface{} for GenericResourceMap fixtures.
func specToMap(t *testing.T, spec interface{}) map[string]interface{} {
	t.Helper()
	buf, err := json.Marshal(spec)
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(buf, &m))
	return m
}

func strPtr(s string) *string {
	return &s
}

// TestCreateOrUpdateMultiple_DoesNotMutateSourceTemplateMetadata guards against a shallow-copy
// aliasing regression: fleetToUpdate := *resource copies Spec.Template.Metadata by pointer, so
// sanitizing the copy must not also wipe the managed fields off the caller-owned resource.
func TestCreateOrUpdateMultiple_DoesNotMutateSourceTemplateMetadata(t *testing.T) {
	ctrl := gomock.NewController(t)
	fleetMock := fleetservice.NewMockService(ctrl)
	fleetMock.EXPECT().
		ReplaceFleet(gomock.Any(), gomock.Any(), "fleet1", gomock.Any(), false).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, fleet domain.Fleet, _ bool) (*domain.Fleet, domain.Status) {
			require.Equal(t, "ResourceSync/owner", lo.FromPtr(fleet.Metadata.Owner))
			require.Equal(t, "owner-uid", lo.FromPtr(fleet.Metadata.OwnerUid))
			return &fleet, domain.StatusOK()
		})

	log := logrus.New()
	rs := NewResourceSync(nil, fleetMock, nil, nil, log, nil, nil)

	resource := &domain.Fleet{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("fleet1")},
	}
	resource.Spec.Template.Metadata = &domain.ObjectMeta{
		Owner:      lo.ToPtr("Fleet/other"),
		Generation: lo.ToPtr(int64(3)),
	}

	err := rs.createOrUpdateMultiple(context.Background(), uuid.New(), &domain.OwnerRef{Kind: domain.ResourceSyncKind, Name: "owner", UID: "owner-uid"}, resource)
	require.NoError(t, err)

	require.Equal(t, "Fleet/other", lo.FromPtr(resource.Spec.Template.Metadata.Owner),
		"sanitizing the copy must not clear Owner off the caller's original resource")
	require.Equal(t, int64(3), lo.FromPtr(resource.Spec.Template.Metadata.Generation),
		"sanitizing the copy must not clear Generation off the caller's original resource")
}

func TestIsValidFile(t *testing.T) {
	// Test the isValidFile function
	testCases := []struct {
		filename string
		expected bool
	}{
		{"fleet.yaml", true},
		{"fleet.yml", true},
		{"fleet.json", true},
		{"fleet.txt", false},
		{"fleet", false},
		{"fleet.yaml.bak", false},
		{"fleet.YAML", false}, // Case sensitive
		{"fleet.YML", false},  // Case sensitive
		{"fleet.JSON", false}, // Case sensitive
	}

	for _, tc := range testCases {
		t.Run(tc.filename, func(t *testing.T) {
			result := isValidFile(tc.filename)
			assert.Equal(t, tc.expected, result, "Filename: %s", tc.filename)
		})
	}
}

func TestSyncComparesUIDOfOwner(t *testing.T) {
	const name = "config"
	meta := func(ownerUID *string) domain.ObjectMeta {
		return domain.ObjectMeta{Name: lo.ToPtr("object"), Owner: lo.ToPtr("ResourceSync/" + name), OwnerUid: ownerUID}
	}
	tests := []struct {
		name     string
		ownerUID *string
		owned    bool
	}{
		{"When the owner has the same UID it should manage the object", lo.ToPtr("uid"), true},
		{"When the owner has only the same name it should not manage the object", lo.ToPtr("other-uid"), false},
		{"When the owner has the same name and no UID it should manage the object", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fleets := fleetservice.NewMockService(ctrl)
			catalogs := catalogservice.NewMockService(ctrl)
			existing := meta(tt.ownerUID)
			item := domain.CatalogItem{Metadata: domain.CatalogItemMeta{Catalog: "catalog", Name: existing.Name, Owner: existing.Owner, OwnerUid: existing.OwnerUid}}
			fleets.EXPECT().GetFleet(gomock.Any(), gomock.Any(), "object", gomock.Any()).Return(&domain.Fleet{Metadata: existing}, domain.StatusOK())
			fleets.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).Return(&domain.FleetList{Items: []domain.Fleet{{Metadata: existing}}}, domain.StatusOK())
			catalogs.EXPECT().GetCatalog(gomock.Any(), gomock.Any(), "object").Return(&domain.Catalog{Metadata: existing}, domain.StatusOK())
			catalogs.EXPECT().GetCatalog(gomock.Any(), gomock.Any(), "catalog").Return(&domain.Catalog{Metadata: existing}, domain.StatusOK())
			catalogs.EXPECT().ListCatalogs(gomock.Any(), gomock.Any(), gomock.Any()).Return(&domain.CatalogList{Items: []domain.Catalog{{Metadata: existing}}}, domain.StatusOK())
			catalogs.EXPECT().GetCatalogItem(gomock.Any(), gomock.Any(), "catalog", "object").Return(&item, domain.StatusOK())
			catalogs.EXPECT().ListAllCatalogItems(gomock.Any(), gomock.Any(), gomock.Any()).Return(&domain.CatalogItemList{Items: []domain.CatalogItem{item}}, domain.StatusOK())
			if tt.owned {
				fleets.EXPECT().DeleteFleet(gomock.Any(), gomock.Any(), "object", false).Return(domain.StatusOK())
			}

			ctx, log, orgID := context.Background(), logrus.New(), uuid.New()
			sync := NewResourceSync(nil, fleets, nil, catalogs, log, nil, nil)
			owner := domain.OwnerRef{Kind: domain.ResourceSyncKind, Name: name, UID: "uid"}
			desired := domain.ObjectMeta{Name: lo.ToPtr("object")}
			check := func(err error) {
				t.Helper()
				if tt.owned {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "ResourceSyncs")
				}
			}
			check(sync.validateFleetNameConflicts(ctx, orgID, []*domain.Fleet{{Metadata: desired}}, owner))
			check(sync.validateCatalogNameConflicts(ctx, orgID, []*domain.Catalog{{Metadata: desired}}, owner))
			check(sync.validateCatalogItemConflicts(ctx, orgID, []*domain.CatalogItem{{Metadata: domain.CatalogItemMeta{Catalog: "catalog", Name: desired.Name}}}, owner))

			rs := &domain.ResourceSync{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name), Uid: lo.ToPtr("uid")}}
			require.NoError(t, sync.SyncFleets(ctx, log, orgID, rs, nil, name))
			staleCatalogs, err := sync.SyncCatalogs(ctx, log, orgID, rs, nil, name)
			require.NoError(t, err)
			staleItems, err := sync.SyncCatalogItems(ctx, log, orgID, rs, nil, name)
			require.NoError(t, err)
			require.Len(t, staleCatalogs, lo.Ternary(tt.owned, 1, 0))
			require.Len(t, staleItems, lo.Ternary(tt.owned, 1, 0))
		})
	}
}
