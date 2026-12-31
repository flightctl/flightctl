package projection

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func testDevice() *model.Device {
	status := domain.NewDeviceStatus()
	status.Summary.Status = domain.DeviceSummaryStatusOnline
	return &model.Device{
		Resource: model.Resource{
			OrgID:  uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			Name:   "device-fingerprint",
			Labels: model.MakeJSONMap(map[string]string{"site": "factory-a"}),
		},
		Status: model.MakeJSONField(status),
	}
}

func TestBuildDeviceBaseProjection(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	builder := NewBuilder(WithClock(func() time.Time { return now }))
	device := testDevice()

	got, err := builder.BuildDevice(device, Source{
		Instance:     LocalInstance,
		Organization: device.OrgID.String(),
		IsLocal:      true,
	})
	require.NoError(t, err)

	require.Equal(t, device.OrgID, got.OrgID)
	require.Equal(t, "device-fingerprint", got.Fingerprint)
	require.Equal(t, "device-fingerprint", got.Name)
	require.Equal(t, LocalInstance, got.SourceInstance)
	require.Equal(t, device.OrgID.String(), got.SourceOrg)
	require.True(t, got.IsLocal)
	require.Equal(t, map[string]string{"site": "factory-a"}, map[string]string(got.Labels))
	require.Equal(t, now, got.LastReceivedAt)
	require.NotNil(t, got.Status)

	var status domain.DeviceStatus
	require.NoError(t, json.Unmarshal(got.Status.Data, &status))
	require.Equal(t, domain.DeviceSummaryStatusOnline, status.Summary.Status)

	// EDM-7248 leaves reference records to EDM-7249.
	require.Nil(t, got.FleetRef)
	require.Nil(t, got.CatalogRefs)
	require.Nil(t, got.RepositoryRefs)
}

func TestBuildCopiesLabels(t *testing.T) {
	builder := NewBuilder()
	device := testDevice()

	got, err := builder.BuildDevice(device, Source{Instance: "parent", Organization: "org"})
	require.NoError(t, err)

	got.Labels["site"] = "changed"
	require.Equal(t, "factory-a", device.Labels["site"], "projection labels must not alias the device labels")
}

func TestBuildUsesExplicitFingerprint(t *testing.T) {
	builder := NewBuilder()
	got, err := builder.Build(Input{
		OrgID:       uuid.New(),
		Fingerprint: "fingerprint-1",
		Name:        "friendly-name",
	}, Source{Instance: "child-1", Organization: "child-org", IsLocal: false})
	require.NoError(t, err)
	require.Equal(t, "fingerprint-1", got.Fingerprint)
	require.Equal(t, "friendly-name", got.Name)
	require.False(t, got.IsLocal)
}

func TestBuildDefaultsMissingIdentityParts(t *testing.T) {
	builder := NewBuilder()
	orgID := uuid.New()

	fromName, err := builder.Build(Input{OrgID: orgID, Name: "name-only"}, Source{Instance: "local", Organization: "org"})
	require.NoError(t, err)
	require.Equal(t, "name-only", fromName.Fingerprint)

	fromFingerprint, err := builder.Build(Input{OrgID: orgID, Fingerprint: "fingerprint-only"}, Source{Instance: "local", Organization: "org"})
	require.NoError(t, err)
	require.Equal(t, "fingerprint-only", fromFingerprint.Name)
}

func TestBuildRejectsInvalidInput(t *testing.T) {
	builder := NewBuilder()
	orgID := uuid.New()
	validSource := Source{Instance: "local", Organization: "org"}

	tests := []struct {
		name   string
		input  Input
		source Source
		want   string
	}{
		{
			name:   "When the organization is missing it should reject the projection",
			input:  Input{Name: "device"},
			source: validSource,
			want:   "org_id is required",
		},
		{
			name:   "When the source instance is missing it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device"},
			source: Source{Organization: "org"},
			want:   "source instance is required",
		},
		{
			name:   "When the source organization is missing it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device"},
			source: Source{Instance: "local"},
			want:   "source organization is required",
		},
		{
			name:   "When both name and fingerprint are missing it should reject the projection",
			input:  Input{OrgID: orgID},
			source: validSource,
			want:   "device name or fingerprint is required",
		},
		{
			name:   "When the status is malformed it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device", Status: json.RawMessage(`{`)},
			source: validSource,
			want:   "device status must contain valid JSON",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := builder.Build(tt.input, tt.source)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestBuildDeviceRejectsNilDevice(t *testing.T) {
	_, err := NewBuilder().BuildDevice(nil, Source{Instance: "local", Organization: "org"})
	require.ErrorContains(t, err, "device must not be nil")
}

func stringPtr(value string) *string {
	return &value
}

type fakeReferenceResolver struct {
	fleets       map[string]*domain.Fleet
	catalogItems map[string]*domain.CatalogItem
	repositories map[string]*domain.Repository
	err          error
}

func referenceKey(orgID uuid.UUID, name string) string {
	return orgID.String() + "/" + name
}

func (f *fakeReferenceResolver) GetFleet(_ context.Context, orgID uuid.UUID, name string) (*domain.Fleet, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.fleets[referenceKey(orgID, name)], nil
}

func (f *fakeReferenceResolver) GetCatalogItem(_ context.Context, orgID uuid.UUID, catalogName, itemName string) (*domain.CatalogItem, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.catalogItems[referenceKey(orgID, catalogName+"/"+itemName)], nil
}

func (f *fakeReferenceResolver) GetRepository(_ context.Context, orgID uuid.UUID, name string) (*domain.Repository, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.repositories[referenceKey(orgID, name)], nil
}

func gitConfigProvider(name, repository string) domain.ConfigProviderSpec {
	git := domain.GitConfigProviderSpec{Name: name}
	git.GitRef.Repository = repository
	git.GitRef.Path = "config"
	git.GitRef.TargetRevision = "main"
	provider := domain.ConfigProviderSpec{}
	_ = provider.FromGitConfigProviderSpec(git)
	return provider
}

func referencedDevice(orgID uuid.UUID) *model.Device {
	device := testDevice()
	device.OrgID = orgID
	device.Owner = util.SetResourceOwner(domain.FleetKind, "edge-fleet")
	device.Spec = model.MakeJSONField(domain.DeviceSpec{
		Os: &domain.DeviceOsSpec{
			CatalogItemRef: &domain.CatalogItemRefSpec{
				Catalog: "default",
				Item:    "rhel-9-bootc",
				Version: "9.4",
				Channel: stringPtr("stable"),
			},
		},
		Config: &[]domain.ConfigProviderSpec{gitConfigProvider("app-config", "app-config")},
	})
	return device
}

func childFleet() *domain.Fleet {
	return &domain.Fleet{
		Metadata: domain.ObjectMeta{
			Name:        stringPtr("edge-fleet"),
			Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "5"},
		},
	}
}

func childCatalogItem() *domain.CatalogItem {
	category := domain.CatalogItemCategorySystem
	return &domain.CatalogItem{
		Metadata: domain.CatalogItemMeta{Name: stringPtr("rhel-9-bootc"), Catalog: "default"},
		Spec: domain.CatalogItemSpec{
			DisplayName:      stringPtr("Red Hat Enterprise Linux 9"),
			ShortDescription: stringPtr("Bootc image"),
			Icon:             stringPtr("https://catalog.example.com/icon.svg"),
			Provider:         stringPtr("Red Hat"),
			Category:         &category,
			Type:             domain.CatalogItemTypeOS,
			Artifacts: []domain.CatalogItemArtifact{
				{Type: domain.CatalogItemArtifactTypeContainer, Uri: "registry.example.com/rhel9"},
			},
			Versions: []domain.CatalogItemVersion{
				{
					Version:    "9.4",
					Channels:   []string{"stable"},
					References: map[domain.CatalogItemArtifactType]string{domain.CatalogItemArtifactTypeContainer: "sha256:abc"},
				},
			},
		},
	}
}

func childRepository(url string) *domain.Repository {
	spec := domain.RepositorySpec{}
	_ = spec.FromGitRepoSpec(domain.GitRepoSpec{
		Type: domain.GitRepoSpecTypeGit,
		Url:  url,
		HttpConfig: &domain.HttpConfig{
			Username: stringPtr("user"),
			Password: stringPtr("secret-value"),
			Token:    stringPtr("token-value"),
			TlsCrt:   stringPtr("tls-certificate"),
			TlsKey:   stringPtr("tls-private-key"),
		},
		SshConfig: &domain.SshConfig{
			SshPrivateKey:        stringPtr("ssh-private-key"),
			PrivateKeyPassphrase: stringPtr("passphrase"),
		},
	})
	return &domain.Repository{
		Metadata: domain.ObjectMeta{Name: stringPtr("app-config")},
		Spec:     spec,
	}
}

func childResolver(orgID uuid.UUID, repositoryURL string) *fakeReferenceResolver {
	return &fakeReferenceResolver{
		fleets:       map[string]*domain.Fleet{referenceKey(orgID, "edge-fleet"): childFleet()},
		catalogItems: map[string]*domain.CatalogItem{referenceKey(orgID, "default/rhel-9-bootc"): childCatalogItem()},
		repositories: map[string]*domain.Repository{referenceKey(orgID, "app-config"): childRepository(repositoryURL)},
	}
}

func decodeFleetRef(t *testing.T, projected *model.FederatedDevice) model.FederatedFleetRef {
	t.Helper()
	require.NotNil(t, projected.FleetRef)
	var ref model.FederatedFleetRef
	require.NoError(t, json.Unmarshal(projected.FleetRef.Data, &ref))
	return ref
}

func decodeCatalogRefs(t *testing.T, projected *model.FederatedDevice) []model.FederatedCatalogItemRef {
	t.Helper()
	if projected.CatalogRefs == nil {
		return nil
	}
	var refs []model.FederatedCatalogItemRef
	require.NoError(t, json.Unmarshal(projected.CatalogRefs.Data, &refs))
	return refs
}

func decodeRepositoryRefs(t *testing.T, projected *model.FederatedDevice) []model.FederatedRepositoryRef {
	t.Helper()
	if projected.RepositoryRefs == nil {
		return nil
	}
	var refs []model.FederatedRepositoryRef
	require.NoError(t, json.Unmarshal(projected.RepositoryRefs.Data, &refs))
	return refs
}

func TestBuildDeviceWithReferencesAllowlist(t *testing.T) {
	orgID := uuid.New()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	builder := NewBuilder(WithClock(func() time.Time { return now }))

	for _, source := range []Source{
		{Instance: LocalInstance, Organization: orgID.String(), IsLocal: true},
		{Instance: "child-1", Organization: "parent-org", IsLocal: false},
	} {
		t.Run(source.Instance, func(t *testing.T) {
			projected, err := builder.BuildDeviceWithReferences(t.Context(), referencedDevice(orgID), source, childResolver(orgID, "https://user:secret-value@git.example.com/org/repo.git"))
			require.NoError(t, err)
			require.Equal(t, source.Instance, projected.SourceInstance)
			require.Equal(t, source.IsLocal, projected.IsLocal)

			require.Equal(t, model.FederatedFleetRef{
				Name:            "edge-fleet",
				TemplateVersion: "5",
				SourceInstance:  source.Instance,
			}, decodeFleetRef(t, projected))

			require.Equal(t, []model.FederatedCatalogItemRef{
				{
					Catalog:          "default",
					Item:             "rhel-9-bootc",
					Version:          "9.4",
					Channel:          "stable",
					DisplayName:      "Red Hat Enterprise Linux 9",
					ShortDescription: "Bootc image",
					Icon:             "https://catalog.example.com/icon.svg",
					Provider:         "Red Hat",
					Category:         "system",
					Type:             "os",
					ResolvedImage:    "registry.example.com/rhel9@sha256:abc",
					Deprecated:       false,
				},
			}, decodeCatalogRefs(t, projected))

			require.Equal(t, []model.FederatedRepositoryRef{
				{Name: "app-config", Type: "git", DisplayURL: "https://git.example.com/org/repo.git"},
			}, decodeRepositoryRefs(t, projected))

			serialized, err := json.Marshal(projected)
			require.NoError(t, err)
			for _, forbidden := range []string{
				"secret-value", "token-value", "tls-certificate", "tls-private-key",
				"ssh-private-key", "passphrase", "renderedConfig", "renderedApplications",
				`"password"`, `"token"`, `"spec"`,
			} {
				require.NotContains(t, string(serialized), forbidden)
			}
		})
	}
}

func TestBuildDeviceWithReferencesFallsBackToDeviceTemplateVersion(t *testing.T) {
	orgID := uuid.New()
	fleet := childFleet()
	fleet.Metadata.Annotations = nil
	resolver := childResolver(orgID, "https://git.example.com/org/repo.git")
	resolver.fleets[referenceKey(orgID, "edge-fleet")] = fleet

	device := referencedDevice(orgID)
	device.Annotations = model.MakeJSONMap(map[string]string{domain.DeviceAnnotationTemplateVersion: "7"})

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), device, Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.NoError(t, err)
	require.Equal(t, "7", decodeFleetRef(t, projected).TemplateVersion)
}

func TestBuildDeviceWithReferencesOmitsMissingReferences(t *testing.T) {
	orgID := uuid.New()
	device := referencedDevice(orgID)
	resolver := &fakeReferenceResolver{
		fleets: map[string]*domain.Fleet{referenceKey(orgID, "edge-fleet"): childFleet()},
	}

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), device, Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.NoError(t, err)
	require.NotNil(t, projected.FleetRef)
	require.Nil(t, projected.CatalogRefs)
	require.Nil(t, projected.RepositoryRefs)
}

func TestBuildDeviceWithReferencesOmitsMissingFleet(t *testing.T) {
	orgID := uuid.New()
	resolver := childResolver(orgID, "https://git.example.com/org/repo.git")
	delete(resolver.fleets, referenceKey(orgID, "edge-fleet"))

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), referencedDevice(orgID), Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.NoError(t, err)
	require.Nil(t, projected.FleetRef)
	require.Len(t, decodeCatalogRefs(t, projected), 1)
	require.Len(t, decodeRepositoryRefs(t, projected), 1)
}

func TestBuildDeviceWithReferencesOmitsUnknownCatalogVersion(t *testing.T) {
	orgID := uuid.New()
	resolver := childResolver(orgID, "https://git.example.com/org/repo.git")
	item := childCatalogItem()
	item.Spec.Versions = nil
	resolver.catalogItems[referenceKey(orgID, "default/rhel-9-bootc")] = item

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), referencedDevice(orgID), Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.NoError(t, err)
	require.Nil(t, projected.CatalogRefs)
	require.Len(t, decodeRepositoryRefs(t, projected), 1)
}

func TestBuildDeviceWithReferencesRefusesUnsanitizableRepositoryURL(t *testing.T) {
	orgID := uuid.New()
	resolver := childResolver(orgID, "https://user:secret-value@")

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), referencedDevice(orgID), Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.Nil(t, projected)
	require.ErrorContains(t, err, "sanitize repository")
	require.NotContains(t, err.Error(), "secret-value")
}

func TestBuildDeviceWithReferencesReturnsResolverErrors(t *testing.T) {
	orgID := uuid.New()
	resolver := childResolver(orgID, "https://git.example.com/org/repo.git")
	resolver.err = errors.New("database unavailable")

	_, err := NewBuilder().BuildDeviceWithReferences(t.Context(), referencedDevice(orgID), Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.ErrorContains(t, err, "database unavailable")
}

func TestBuildDeviceWithReferencesNeverResolvesParentObjects(t *testing.T) {
	childOrgID := uuid.New()
	parentOrgID := uuid.New()
	device := referencedDevice(childOrgID)

	resolver := &fakeReferenceResolver{
		fleets: map[string]*domain.Fleet{
			referenceKey(parentOrgID, "edge-fleet"): {
				Metadata: domain.ObjectMeta{
					Name:        stringPtr("edge-fleet"),
					Annotations: &map[string]string{domain.FleetAnnotationTemplateVersion: "PARENT-ONLY"},
				},
			},
		},
		catalogItems: map[string]*domain.CatalogItem{
			referenceKey(parentOrgID, "default/rhel-9-bootc"): {
				Metadata: domain.CatalogItemMeta{Name: stringPtr("rhel-9-bootc"), Catalog: "default"},
				Spec: domain.CatalogItemSpec{
					DisplayName: stringPtr("PARENT-ONLY"),
					Versions: []domain.CatalogItemVersion{
						{Version: "9.4", References: map[domain.CatalogItemArtifactType]string{domain.CatalogItemArtifactTypeContainer: "parent"}},
					},
				},
			},
		},
		repositories: map[string]*domain.Repository{
			referenceKey(parentOrgID, "app-config"): childRepository("https://parent-only.example.com/repo.git"),
		},
	}

	projected, err := NewBuilder().BuildDeviceWithReferences(t.Context(), device, Source{Instance: "child-1", Organization: "parent-org"}, resolver)
	require.NoError(t, err)
	require.Nil(t, projected.FleetRef)
	require.Nil(t, projected.CatalogRefs)
	require.Nil(t, projected.RepositoryRefs)

	serialized, err := json.Marshal(projected)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), "PARENT-ONLY")
	require.NotContains(t, string(serialized), "parent-only.example.com")
}
