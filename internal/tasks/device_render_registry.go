package tasks

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/appspec"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/service/common"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/samber/lo"
)

func (t *DeviceRenderLogic) WithRegistryConfigSnapshotFactory(factory registryconfig.SnapshotFactory) *DeviceRenderLogic {
	t.registrySnapshotFactory = factory
	return t
}

type registryPullNeeds []registryconfig.PullNeed

func (needs *registryPullNeeds) add(ref string, consumer registryconfig.Consumer, user string) {
	if ref == "" {
		return
	}
	destination := "containers:" + user
	if consumer == registryconfig.ConsumerHelmChart {
		destination = "helm-chart:root"
	}
	if consumer == registryconfig.ConsumerOS {
		destination = "os:root"
	}
	*needs = append(*needs, registryconfig.PullNeed{Reference: ref, Consumer: consumer, User: user, Destination: destination})
}

func (needs *registryPullNeeds) hints(entries *[]api.ImageDeltaHint, consumer registryconfig.Consumer, user string) {
	for _, hint := range lo.FromPtr(entries) {
		needs.add(hint.TargetImage, consumer, user)
		needs.add(hint.DeltaImage, consumer, user)
	}
}

func (needs *registryPullNeeds) image(provider imageHintProvider, consumer registryconfig.Consumer, user string) error {
	spec, err := provider.AsImageApplicationProviderSpec()
	if err != nil {
		return errors.New("decoding registry image provider")
	}
	needs.add(spec.Image, consumer, user)
	needs.add(lo.FromPtr(spec.DeltaImage), consumer, user)
	nestedConsumer := consumer
	if consumer == registryconfig.ConsumerHelmChart {
		nestedConsumer = registryconfig.ConsumerHelmImage
	}
	needs.hints(spec.DeltaImages, nestedConsumer, user)
	return nil
}

func (needs *registryPullNeeds) volumes(entries *[]api.ApplicationVolume, consumer registryconfig.Consumer, user string) error {
	for _, volume := range lo.FromPtr(entries) {
		kind, err := volume.Type()
		if err != nil {
			return errors.New("decoding registry volume type")
		}
		switch kind {
		case api.ImageApplicationVolumeProviderType:
			spec, err := volume.AsImageVolumeProviderSpec()
			if err != nil {
				return errors.New("decoding registry image volume")
			}
			needs.add(spec.Image.Reference, consumer, user)
		case api.ImageMountApplicationVolumeProviderType:
			spec, err := volume.AsImageMountVolumeProviderSpec()
			if err != nil {
				return errors.New("decoding registry image-mount volume")
			}
			needs.add(spec.Image.Reference, consumer, user)
		}
	}
	return nil
}

func (t *deviceRenderState) collectRegistryPullNeeds(apps []domain.ApplicationProviderSpec, osImage, osDeltaImage string) ([]registryconfig.PullNeed, error) {
	var needs registryPullNeeds
	for _, app := range apps {
		kind, err := app.GetAppType()
		if err != nil {
			return nil, errors.New("decoding registry application type")
		}
		switch kind {
		case api.AppTypeContainer:
			spec, err := app.AsContainerApplication()
			if err != nil {
				return nil, errors.New("decoding container registry needs")
			}
			user := spec.RunAsWithDefault().String()
			if err := needs.image(&spec, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
			if err := needs.volumes(spec.Volumes, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
		case api.AppTypeCompose:
			spec, err := app.AsComposeApplication()
			if err != nil {
				return nil, errors.New("decoding Compose registry needs")
			}
			user := spec.RunAsWithDefault().String()
			if err := needs.image(&spec, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
			if err := needs.volumes(spec.Volumes, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
			if spec.Type() == api.InlineApplicationProviderType {
				inline, err := spec.AsInlineApplicationProviderSpec()
				if err != nil {
					return nil, errors.New("decoding inline Compose registry needs")
				}
				needs.hints(inline.DeltaImages, registryconfig.ConsumerContainer, user)
				parsed, err := appspec.ParseComposeFromSpec(inline.Inline)
				if err != nil {
					t.log.WithField("application", lo.FromPtr(spec.Name)).Warn("Inline Compose registry discovery is incomplete; retaining known references")
				} else {
					for _, service := range parsed.Services {
						needs.add(service.Image, registryconfig.ConsumerContainer, user)
					}
				}
			}
		case api.AppTypeQuadlet:
			spec, err := app.AsQuadletApplication()
			if err != nil {
				return nil, errors.New("decoding Quadlet registry needs")
			}
			user := spec.RunAsWithDefault().String()
			if err := needs.image(&spec, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
			if err := needs.volumes(spec.Volumes, registryconfig.ConsumerContainer, user); err != nil {
				return nil, err
			}
			if spec.Type() == api.InlineApplicationProviderType {
				inline, err := spec.AsInlineApplicationProviderSpec()
				if err != nil {
					return nil, errors.New("decoding inline Quadlet registry needs")
				}
				needs.hints(inline.DeltaImages, registryconfig.ConsumerContainer, user)
				refs, err := appspec.ParseQuadletImageReferencesFromSpec(inline.Inline)
				if err != nil {
					t.log.WithField("application", lo.FromPtr(spec.Name)).Warn("Inline Quadlet registry discovery is incomplete; retaining known references")
				} else {
					for _, ref := range refs {
						needs.add(ref, registryconfig.ConsumerContainer, user)
					}
				}
			}
		case api.AppTypeHelm:
			spec, err := app.AsHelmApplication()
			if err != nil {
				return nil, errors.New("decoding Helm registry needs")
			}
			if err := needs.image(&spec, registryconfig.ConsumerHelmChart, api.RootUsername.String()); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported rendered registry consumer %q", kind)
		}
	}
	needs.add(osImage, registryconfig.ConsumerOS, api.RootUsername.String())
	needs.add(osDeltaImage, registryconfig.ConsumerOS, api.RootUsername.String())
	slices.SortFunc(needs, func(a, b registryconfig.PullNeed) int {
		return cmp.Or(cmp.Compare(a.Reference, b.Reference), cmp.Compare(a.Consumer, b.Consumer), cmp.Compare(a.User, b.User), cmp.Compare(a.Destination, b.Destination))
	})
	return slices.Compact(needs), nil
}

type registryAuthoredFiles map[string]bool

func (files registryAuthoredFiles) auth(need registryconfig.PullNeed) bool {
	switch need.Consumer {
	case registryconfig.ConsumerOS:
		return files[consts.OSTreeAuthPath]
	case registryconfig.ConsumerHelmChart:
		return files[consts.HelmRegistryConfigPath] || files[consts.RootContainersAuthPath]
	default:
		return api.Username(need.User).WithDefault(api.RootUsername).IsRootUser() && files[consts.RootContainersAuthPath]
	}
}

func (files registryAuthoredFiles) policy(consumer registryconfig.Consumer) bool {
	// Helm chart options and the device-local CRI backend can require settings outside containers policy.
	if consumer == registryconfig.ConsumerHelmChart || consumer == registryconfig.ConsumerHelmImage {
		return false
	}
	for path := range files {
		if path == consts.ContainersRegistriesConfPath || (filepath.Dir(path) == consts.ContainersRegistriesConfDir && strings.HasSuffix(path, ".conf")) {
			return true
		}
	}
	return false
}

func (t *deviceRenderState) renderRegistryConfigResources(ctx context.Context, rendered *RenderedSpec, osHints *deviceservice.RenderedOSHints) error {
	var apps []domain.ApplicationProviderSpec
	if len(rendered.Applications) > 0 {
		if err := json.Unmarshal(rendered.Applications, &apps); err != nil {
			return errors.New("decoding registry applications")
		}
	}
	var providers []domain.ConfigProviderSpec
	if len(rendered.Config) > 0 {
		if err := json.Unmarshal(rendered.Config, &providers); err != nil {
			return errors.New("decoding registry authored files")
		}
	}
	authored := registryAuthoredFiles{}
	for _, provider := range providers {
		inline, err := provider.AsInlineConfigProviderSpec()
		if err != nil {
			return errors.New("decoding rendered inline registry files")
		}
		for _, file := range inline.Inline {
			authored[filepath.Clean(file.Path)] = true
		}
	}
	deltaImage := ""
	if osHints != nil {
		deltaImage = lo.FromPtr(osHints.DeltaImage)
	}
	needs, err := t.collectRegistryPullNeeds(apps, rendered.OsImage, deltaImage)
	if err != nil {
		return err
	}
	if len(needs) == 0 {
		rendered.ociEndpointDependencies = []model.OCIEndpointDependency{}
		return nil
	}
	for i := range needs {
		needs[i].SuppressAuthentication = authored.auth(needs[i])
	}
	var candidates []registryconfig.Candidate
	params := domain.ListRepositoriesParams{}
	for {
		page, status := t.repositorySvc.ListRepositories(ctx, t.orgId, params)
		if err := common.ApiStatusToErr(status); err != nil {
			return fmt.Errorf("listing registry repositories: %w", err)
		}
		for _, repo := range page.Items {
			candidates = append(candidates, registryconfig.Candidate{OrganizationID: t.orgId, Repository: repo})
		}
		if lo.FromPtr(page.Metadata.Continue) == "" {
			break
		}
		params.Continue = page.Metadata.Continue
	}
	snapshot, err := t.registrySnapshotFactory(t.orgId, candidates)
	if err != nil {
		return err
	}
	composition, err := snapshot.Compose(needs)
	if err != nil {
		return err
	}
	fingerprints, err := registryconfig.EndpointFingerprints(t.orgId, candidates)
	if err != nil {
		return err
	}
	resources, err := registryConfigResources(ctx, composition, authored)
	if err != nil {
		return err
	}
	if len(resources) != 0 {
		rendered.ConfigResources, err = json.Marshal(resources)
		if err != nil {
			return err
		}
	}
	rendered.ociEndpointDependencies = registryEndpointDependencies(composition.Selections, fingerprints)
	return nil
}

func registryEndpointDependencies(selections []registryconfig.Selection, fingerprints registryconfig.EndpointFingerprintSet) []model.OCIEndpointDependency {
	// Selections include needs that produce no configuration resource.
	endpoints := make(map[string]struct{})
	for _, selection := range selections {
		endpoints[selection.Registry] = struct{}{}
	}
	dependencies := make([]model.OCIEndpointDependency, 0, len(endpoints))
	for _, endpoint := range slices.Sorted(maps.Keys(endpoints)) {
		dependencies = append(dependencies, model.OCIEndpointDependency{Endpoint: endpoint, Fingerprint: fingerprints.ForEndpoint(endpoint)})
	}
	return dependencies
}

func registryConfigResources(ctx context.Context, composition *registryconfig.Composition, files registryAuthoredFiles) ([]domain.ConfigResource, error) {
	endpoints := map[string]registryconfig.EndpointConfig{}
	for _, endpoint := range composition.Endpoints {
		endpoints[endpoint.Registry] = endpoint
	}
	grouped := map[string]map[string]*api.RegistryConfigAccess{}
	for _, selection := range composition.Selections {
		endpoint, ok := endpoints[selection.Registry]
		switch selection.Outcome {
		case registryconfig.OutcomeSelected, registryconfig.OutcomeAllowed:
			if !ok {
				return nil, errors.New("registry selection has no endpoint configuration")
			}
		case registryconfig.OutcomeUnmatched:
			// Helm credentials are registry-wide; this chart's matching path scopes can still supply endpoint settings.
			if selection.Need.Consumer != registryconfig.ConsumerHelmChart || !selection.EndpointMatched || !ok {
				continue
			}
		default:
			continue
		}
		var auth *api.OciAuth
		if selection.Outcome == registryconfig.OutcomeSelected && selection.Supplier != nil && !selection.Need.SuppressAuthentication && !files.auth(selection.Need) {
			selected, err := registrySupplierAuth(ctx, selection.Supplier)
			if err != nil {
				return nil, err
			}
			auth = selected
		}
		if auth == nil && endpoint.CABundle == "" && files.policy(selection.Need.Consumer) {
			continue
		}
		authBytes, err := json.Marshal(auth)
		if err != nil {
			return nil, errors.New("encoding selected registry authentication")
		}
		key := selection.Scope + "\x00" + string(authBytes)
		if grouped[selection.Registry] == nil {
			grouped[selection.Registry] = map[string]*api.RegistryConfigAccess{}
		}
		access := grouped[selection.Registry][key]
		if access == nil {
			access = &api.RegistryConfigAccess{Scope: lo.ToPtr(selection.Scope), Authentication: auth}
			grouped[selection.Registry][key] = access
		}
		consumer := api.RegistryConfigConsumer{Type: api.RegistryConfigConsumerType(selection.Need.Consumer)}
		if selection.Need.User != "" {
			consumer.User = lo.ToPtr(api.Username(selection.Need.User))
		}
		access.Consumers = append(access.Consumers, consumer)
	}
	compareConsumers := func(a, b api.RegistryConfigConsumer) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(lo.FromPtr(a.User), lo.FromPtr(b.User)))
	}
	var resources []domain.ConfigResource
	registries := make([]string, 0, len(grouped))
	for registry := range grouped {
		registries = append(registries, registry)
	}
	slices.Sort(registries)
	for _, registry := range registries {
		endpoint := endpoints[registry]
		resource := api.RegistryConfigResource{Type: api.Registry, Name: "registry:" + registry, Registry: registry, Scheme: api.RegistryConfigResourceScheme(endpoint.Scheme), SkipServerVerification: lo.ToPtr(endpoint.SkipServerVerification)}
		if endpoint.CABundle != "" {
			resource.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString([]byte(endpoint.CABundle)))
		}
		for _, access := range grouped[registry] {
			slices.SortFunc(access.Consumers, compareConsumers)
			access.Consumers = slices.CompactFunc(access.Consumers, func(a, b api.RegistryConfigConsumer) bool {
				return a.Type == b.Type && lo.FromPtr(a.User) == lo.FromPtr(b.User)
			})
			resource.Access = append(resource.Access, *access)
		}
		slices.SortFunc(resource.Access, func(a, b api.RegistryConfigAccess) int {
			return cmp.Or(cmp.Compare(lo.FromPtr(a.Scope), lo.FromPtr(b.Scope)), slices.CompareFunc(a.Consumers, b.Consumers, compareConsumers))
		})
		var union domain.ConfigResource
		if err := union.FromRegistryConfigResource(resource); err != nil {
			return nil, err
		}
		resources = append(resources, union)
	}
	if errs := api.ValidateConfigResources(resources); len(errs) > 0 {
		return nil, fmt.Errorf("invalid rendered registry configuration: %w", errors.Join(errs...))
	}
	return resources, nil
}

func registrySupplierAuth(ctx context.Context, supplier *domain.Repository) (*api.OciAuth, error) {
	spec, err := supplier.Spec.AsOciRepoSpec()
	if err != nil {
		return nil, errors.New("decoding selected registry authentication")
	}
	if spec.OciAuth == nil {
		return nil, nil
	}
	dockerAuth, err := spec.OciAuth.AsDockerAuth()
	if err != nil {
		return nil, errors.New("decoding selected registry authentication")
	}
	// The rendered resource carries the usable password and is encrypted separately at rest.
	password, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(dockerAuth.Password))
	if err != nil {
		return nil, errors.New("decrypting selected registry password")
	}
	dockerAuth.Password = password.String()
	var auth api.OciAuth
	if err := auth.FromDockerAuth(dockerAuth); err != nil {
		return nil, errors.New("encoding selected registry authentication")
	}
	return &auth, nil
}
