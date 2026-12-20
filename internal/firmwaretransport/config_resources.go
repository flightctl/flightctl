package firmwaretransport

import (
	"encoding/json"
	"errors"
	"slices"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/samber/lo"
)

// TargetDigest binds rendered transport to the complete admitted firmware target.
func TargetDigest(target *api.FirmwareSpec) (string, error) {
	if target == nil {
		return "", errors.New("missing firmware target")
	}
	data, err := json.Marshal(target)
	if err != nil {
		return "", errors.New("invalid firmware target")
	}
	return firmwarepolicy.Hash(data), nil
}

// ConfigResources serializes admitted sources through the shared rendered resource contract.
func ConfigResources(binding Binding, target *api.FirmwareSpec, descriptorDigest string) ([]api.ConfigResource, error) {
	binding, err := normalize(binding)
	if err != nil {
		return nil, err
	}
	if _, err := Canonicalize(binding); err != nil {
		return nil, err
	}
	digest, err := TargetDigest(target)
	if err != nil {
		return nil, err
	}
	resources := make([]api.ConfigResource, 0, len(binding.Sources))
	for _, source := range binding.Sources {
		entry := api.HttpConfigResource{
			Type: api.HttpConfigResourceTypeHttp, Name: "http:" + source.Repository,
			Repository: source.Repository, Url: source.URL,
			Consumer: api.HttpConfigResourceConsumer{
				Type: api.HttpConfigResourceConsumerTypeFirmware, IntentDigest: digest, DescriptorDigest: descriptorDigest,
			},
		}
		if source.CACrt != "" || source.Auth != nil {
			entry.HttpConfig = &api.HttpConfig{CaCrt: stringPtr(source.CACrt)}
			if auth := source.Auth; auth != nil {
				entry.HttpConfig.Username = stringPtr(auth.Username)
				entry.HttpConfig.Password = stringPtr(auth.Password)
				entry.HttpConfig.Token = stringPtr(auth.Token)
				entry.HttpConfig.TlsCrt = stringPtr(auth.TLSCrt)
				entry.HttpConfig.TlsKey = stringPtr(auth.TLSKey)
			}
		}
		var resource api.ConfigResource
		if err := resource.FromHttpConfigResource(entry); err != nil {
			return nil, errors.New("could not encode HTTP Repository resource")
		}
		resources = append(resources, resource)
	}
	return resources, nil
}

// SelectedBinding extracts only the selected sources from the current admitted render.
func SelectedBinding(target *api.Device, repositories []string, descriptorDigest string) (Binding, error) {
	if target == nil || target.Spec == nil || target.Spec.ConfigResources == nil || len(repositories) == 0 {
		return Binding{}, errors.New("selected firmware Repository resources are unavailable")
	}
	digest, err := TargetDigest(target.Spec.Firmware)
	if err != nil {
		return Binding{}, err
	}
	binding := Binding{APIVersion: Version}
	for _, resource := range *target.Spec.ConfigResources {
		kind, _ := resource.Discriminator()
		if kind != string(api.HttpConfigResourceTypeHttp) {
			continue
		}
		entry, err := resource.AsHttpConfigResource()
		if err != nil {
			return Binding{}, errors.New("invalid HTTP Repository resource")
		}
		if !slices.Contains(repositories, entry.Repository) {
			continue
		}
		if entry.Consumer.Type != api.HttpConfigResourceConsumerTypeFirmware || entry.Consumer.IntentDigest != digest ||
			entry.Consumer.DescriptorDigest != descriptorDigest || len(resource.Validate()) != 0 {
			return Binding{}, errors.New("selected Repository resource does not match the admitted firmware target")
		}
		source := Source{Repository: entry.Repository, URL: entry.Url}
		if cfg := entry.HttpConfig; cfg != nil {
			source.CACrt = lo.FromPtr(cfg.CaCrt)
			if cfg.Username != nil || cfg.Password != nil || cfg.Token != nil || cfg.TlsCrt != nil || cfg.TlsKey != nil {
				source.Auth = &Auth{Username: lo.FromPtr(cfg.Username), Password: lo.FromPtr(cfg.Password),
					Token: lo.FromPtr(cfg.Token), TLSCrt: lo.FromPtr(cfg.TlsCrt), TLSKey: lo.FromPtr(cfg.TlsKey)}
			}
		}
		binding.Sources = append(binding.Sources, source)
	}
	if len(binding.Sources) != len(repositories) {
		return Binding{}, errors.New("selected firmware Repository resources are unavailable")
	}
	data, err := Canonicalize(binding)
	if err != nil {
		return Binding{}, errors.New("invalid selected firmware Repository resources")
	}
	return Decode(data)
}

func stringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
