package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
)

// ReferenceResolver resolves referenced objects from the source instance. A
// resolver must never fall back to objects owned by another instance. Returning
// (nil, nil) means the referenced object is not available; the reference is
// then omitted and the device remains visible as unresolved.
type ReferenceResolver interface {
	GetFleet(ctx context.Context, orgID uuid.UUID, name string) (*domain.Fleet, error)
	GetCatalogItem(ctx context.Context, orgID uuid.UUID, catalogName, itemName string) (*domain.CatalogItem, error)
	GetRepository(ctx context.Context, orgID uuid.UUID, name string) (*domain.Repository, error)
}

// BuildDeviceWithReferences builds the same flattened projection as
// BuildDevice and adds allowlisted fleet, catalog item, and sanitized
// repository display records. References are resolved only through resolver,
// which is bound to the source instance's own objects.
func (b *Builder) BuildDeviceWithReferences(ctx context.Context, device *model.Device, source Source, resolver ReferenceResolver) (*model.FederatedDevice, error) {
	projected, err := b.BuildDevice(device, source)
	if err != nil {
		return nil, err
	}
	if err := addReferences(ctx, projected, device, source, resolver); err != nil {
		return nil, err
	}
	if err := projected.Validate(); err != nil {
		return nil, err
	}
	return projected, nil
}

func addReferences(ctx context.Context, projected *model.FederatedDevice, device *model.Device, source Source, resolver ReferenceResolver) error {
	if resolver == nil {
		return nil
	}
	var spec *domain.DeviceSpec
	if device.Spec != nil {
		spec = &device.Spec.Data
	}
	if err := addFleetReference(ctx, projected, device, source, resolver); err != nil {
		return err
	}
	if err := addCatalogReferences(ctx, projected, device.OrgID, spec, resolver); err != nil {
		return err
	}
	return addRepositoryReferences(ctx, projected, device.OrgID, spec, resolver)
}

func addFleetReference(ctx context.Context, projected *model.FederatedDevice, device *model.Device, source Source, resolver ReferenceResolver) error {
	if device.Owner == nil {
		return nil
	}
	kind, name, err := util.GetResourceOwner(device.Owner)
	if err != nil || kind != domain.FleetKind || strings.TrimSpace(name) == "" {
		return nil
	}

	fleet, err := resolver.GetFleet(ctx, device.OrgID, name)
	if err != nil {
		if isMissingReference(err) {
			return nil
		}
		return fmt.Errorf("resolve fleet %q: %w", name, err)
	}
	if fleet == nil {
		return nil
	}

	ref := model.FederatedFleetRef{
		Name:           name,
		SourceInstance: source.Instance,
	}
	if fleet.Metadata.Annotations != nil {
		ref.TemplateVersion = (*fleet.Metadata.Annotations)[domain.FleetAnnotationTemplateVersion]
	}
	if ref.TemplateVersion == "" {
		ref.TemplateVersion = device.Annotations[domain.DeviceAnnotationTemplateVersion]
	}
	return setReferenceField(&projected.FleetRef, ref)
}

func addCatalogReferences(ctx context.Context, projected *model.FederatedDevice, orgID uuid.UUID, spec *domain.DeviceSpec, resolver ReferenceResolver) error {
	if spec == nil {
		return nil
	}

	refs := common.CollectCatalogItemRefs(spec)
	records := make([]model.FederatedCatalogItemRef, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		key := strings.Join([]string{ref.Catalog, ref.Item, ref.Version, stringValue(ref.Channel)}, "\x00")
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		item, err := resolver.GetCatalogItem(ctx, orgID, ref.Catalog, ref.Item)
		if err != nil {
			if isMissingReference(err) {
				continue
			}
			return fmt.Errorf("resolve catalog item %s/%s: %w", ref.Catalog, ref.Item, err)
		}
		if item == nil {
			continue
		}
		if record, ok := catalogItemDisplayRecord(item, ref); ok {
			records = append(records, record)
		}
	}
	if len(records) == 0 {
		return nil
	}
	return setReferenceField(&projected.CatalogRefs, records)
}

func catalogItemDisplayRecord(item *domain.CatalogItem, ref domain.CatalogItemRefSpec) (model.FederatedCatalogItemRef, bool) {
	record := model.FederatedCatalogItemRef{
		Catalog: ref.Catalog,
		Item:    ref.Item,
		Version: ref.Version,
	}
	version := item.Spec.FindVersion(ref.Version)
	if version == nil {
		return record, false
	}

	if ref.Channel != nil {
		record.Channel = *ref.Channel
	} else if len(version.Channels) > 0 {
		record.Channel = version.Channels[0]
	}
	if item.Spec.DisplayName != nil {
		record.DisplayName = *item.Spec.DisplayName
	}
	if item.Spec.ShortDescription != nil {
		record.ShortDescription = *item.Spec.ShortDescription
	}
	if item.Spec.Icon != nil {
		record.Icon = *item.Spec.Icon
	}
	if item.Spec.Provider != nil {
		record.Provider = *item.Spec.Provider
	}
	if item.Spec.Category != nil {
		record.Category = string(*item.Spec.Category)
	}
	record.Type = string(item.Spec.Type)
	record.ResolvedImage = resolveCatalogImage(&item.Spec, version)
	record.Deprecated = item.Spec.Deprecation != nil || version.Deprecation != nil
	return record, true
}

func resolveCatalogImage(spec *domain.CatalogItemSpec, version *domain.CatalogItemVersion) string {
	if spec == nil || version == nil {
		return ""
	}
	if artifact := spec.FindArtifact(domain.CatalogItemArtifactTypeContainer); artifact != nil {
		if reference := version.References[domain.CatalogItemArtifactTypeContainer]; reference != "" {
			return joinImageReference(artifact.Uri, reference)
		}
	}
	for _, artifact := range spec.Artifacts {
		if reference := version.References[artifact.Type]; reference != "" {
			return joinImageReference(artifact.Uri, reference)
		}
	}
	return ""
}

func joinImageReference(uri, reference string) string {
	if uri == "" || reference == "" {
		return ""
	}
	separator := ":"
	if strings.Contains(reference, ":") {
		separator = "@"
	}
	return uri + separator + reference
}

func addRepositoryReferences(ctx context.Context, projected *model.FederatedDevice, orgID uuid.UUID, spec *domain.DeviceSpec, resolver ReferenceResolver) error {
	if spec == nil {
		return nil
	}

	names := repositoryNames(spec)
	records := make([]model.FederatedRepositoryRef, 0, len(names))
	for _, name := range names {
		repo, err := resolver.GetRepository(ctx, orgID, name)
		if err != nil {
			if isMissingReference(err) {
				continue
			}
			return fmt.Errorf("resolve repository %q: %w", name, err)
		}
		if repo == nil {
			continue
		}
		record, ok, err := repositoryDisplayRecord(name, repo)
		if err != nil {
			return err
		}
		if ok {
			records = append(records, record)
		}
	}
	if len(records) == 0 {
		return nil
	}
	return setReferenceField(&projected.RepositoryRefs, records)
}

func repositoryNames(spec *domain.DeviceSpec) []string {
	names := firmware.CollectConfigRepositoryRefs(spec.Config)
	// Config resources name the repositories that supplied generated
	// configuration. Only the name is used; the resource body is never copied
	// into the projection.
	if spec.ConfigResources != nil {
		for _, resource := range *spec.ConfigResources {
			kind, err := resource.Discriminator()
			if err != nil || kind != string(domain.HttpConfigResourceTypeHttp) {
				continue
			}
			httpResource, err := resource.AsHttpConfigResource()
			if err == nil && httpResource.Repository != "" {
				names = append(names, httpResource.Repository)
			}
		}
	}
	sort.Strings(names)
	return compactStrings(names)
}

func compactStrings(sorted []string) []string {
	if len(sorted) == 0 {
		return nil
	}
	result := make([]string, 0, len(sorted))
	for _, value := range sorted {
		if value == "" {
			continue
		}
		if len(result) > 0 && result[len(result)-1] == value {
			continue
		}
		result = append(result, value)
	}
	return result
}

func repositoryDisplayRecord(name string, repo *domain.Repository) (model.FederatedRepositoryRef, bool, error) {
	record := model.FederatedRepositoryRef{Name: name}
	if repo.Metadata.Name != nil && *repo.Metadata.Name != "" {
		record.Name = *repo.Metadata.Name
	}

	kind, err := repo.Spec.Discriminator()
	if err != nil {
		return record, false, nil
	}

	var rawURL string
	switch kind {
	case string(domain.RepoSpecTypeGit):
		spec, err := repo.Spec.AsGitRepoSpec()
		if err != nil {
			return record, false, nil
		}
		rawURL = spec.Url
	case string(domain.RepoSpecTypeHttp):
		spec, err := repo.Spec.AsHttpRepoSpec()
		if err != nil {
			return record, false, nil
		}
		rawURL = spec.Url
	case string(domain.RepoSpecTypeOci):
		spec, err := repo.Spec.AsOciRepoSpec()
		if err != nil {
			return record, false, nil
		}
		rawURL = ociDisplayURL(spec)
	default:
		return record, false, nil
	}

	displayURL, err := model.SanitizeRepositoryURL(rawURL)
	if err != nil {
		return record, false, fmt.Errorf("sanitize repository %q display URL: %w", name, err)
	}
	record.Type = kind
	record.DisplayURL = displayURL
	return record, true, nil
}

func ociDisplayURL(spec domain.OciRepoSpec) string {
	registry := strings.TrimSpace(spec.Registry)
	if registry == "" {
		return ""
	}
	base := registry
	if !strings.Contains(base, "://") {
		scheme := "https"
		if spec.Scheme != nil && *spec.Scheme != "" {
			scheme = string(*spec.Scheme)
		}
		base = scheme + "://" + base
	}
	base = strings.TrimRight(base, "/")
	path := ""
	if spec.Repository != nil {
		path = strings.Trim(*spec.Repository, "/")
	}
	if path == "" && spec.Namespace != nil {
		path = strings.Trim(*spec.Namespace, "/")
	}
	if path != "" {
		base += "/" + path
	}
	return base
}

func setReferenceField(target **model.JSONField[json.RawMessage], value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	*target = model.MakeJSONField(json.RawMessage(data))
	return nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func isMissingReference(err error) bool {
	return errors.Is(err, flterrors.ErrResourceNotFound) || errors.Is(err, flterrors.ErrParentResourceNotFound)
}
