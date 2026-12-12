package common

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

var ErrFirmwareTransportBackendUnavailable = errors.New("firmware transport authorization backend is unavailable")

// FirmwareTransportSnapshot keeps the admitted intent, Repository revisions and binding together at rest.
type FirmwareTransportSnapshot struct {
	IntentDigest     string                 `json:"intentDigest"`
	DescriptorDigest string                 `json:"descriptorDigest"`
	Repositories     []FirmwareRepoRevision `json:"repositories"`
	Binding          json.RawMessage        `json:"binding"`
}

type FirmwareRepoRevision struct {
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"createdAt"`
	Generation int64     `json:"generation"`
	Version    string    `json:"version,omitempty"`
}

// ResolveFirmwareTransport resolves only authorized candidates for a concrete firmware target.
func ResolveFirmwareTransport(ctx context.Context, orgId uuid.UUID, provider ApprovedDescriptorProvider,
	getRepository RepositoryGetter, firmware *domain.FirmwareSpec) (*FirmwareTransportSnapshot, error) {
	if firmware == nil {
		return nil, nil
	}
	if len(firmware.Validate(false)) != 0 || getRepository == nil {
		return nil, errors.New("firmware transport requires a valid concrete target and Repository lookup")
	}
	approved, err := resolveFirmwareRelease(ctx, provider, firmware.Updater.Name, firmware.Updater.Version)
	if err != nil {
		return nil, ErrFirmwareTransportBackendUnavailable
	}
	if approved == nil || !approved.Approved || approved.PrepareAccess == nil {
		return nil, errors.New("approved firmware Repository access is unavailable")
	}
	repositories := make(map[string]*domain.Repository)
	var lookupUnavailable bool
	admission, status := validateResolvedFirmwareIntent(ctx, orgId, approved, func(ctx context.Context, org uuid.UUID, name string) (*domain.Repository, domain.Status) {
		repository, status := getRepository(ctx, org, name)
		lookupUnavailable = lookupUnavailable || status.Code >= http.StatusInternalServerError
		if repository != nil {
			repositories[name] = repository
		}
		return repository, status
	}, firmware, FirmwareStandalone)
	if lookupUnavailable {
		return nil, ErrFirmwareTransportBackendUnavailable
	}
	if status.Code != http.StatusOK || len(admission.Deferred) != 0 || len(admission.ConcreteRepositoryRefs) == 0 {
		return nil, errors.New("firmware Repository candidates are unavailable or invalid")
	}

	intent, err := json.Marshal(firmware)
	if err != nil {
		return nil, errors.New("invalid firmware transport intent")
	}
	snapshot := &FirmwareTransportSnapshot{IntentDigest: firmwarepolicy.Hash(intent), DescriptorDigest: firmwarepolicy.Hash(approved.DescriptorJSON)}
	binding := firmwaretransport.Binding{APIVersion: firmwaretransport.Version}
	configs := make([]*domain.HttpConfig, 0, len(repositories))
	for _, name := range admission.ConcreteRepositoryRefs {
		if !slices.Contains(approved.PrepareAccess.NetworkRepositories, name) {
			return nil, fmt.Errorf("firmware Repository %q lacks a prepare network grant", name)
		}
		repo := repositories[name]
		spec, err := repo.Spec.AsHttpRepoSpec()
		if err != nil || spec.Type != domain.HttpRepoSpecTypeHttp {
			return nil, fmt.Errorf("firmware Repository %q is not an HTTP Repository", name)
		}
		base, err := firmwaretransport.CanonicalURL(spec.Url)
		if err != nil {
			return nil, fmt.Errorf("firmware Repository %q: %w", name, err)
		}
		source := firmwaretransport.Source{Repository: name, URL: base.String()}
		if config := spec.HttpConfig; config != nil {
			if lo.FromPtr(config.SkipServerVerification) {
				return nil, fmt.Errorf("firmware Repository %q disables TLS server verification", name)
			}
			if hasFirmwareCredentials(config) && !slices.Contains(approved.PrepareAccess.CredentialRepositories, name) {
				return nil, fmt.Errorf("firmware Repository %q lacks a prepare credential grant", name)
			}
			source.CACrt = lo.FromPtr(config.CaCrt)
		}
		binding.Sources = append(binding.Sources, source)
		configs = append(configs, spec.HttpConfig)
		revision := FirmwareRepoRevision{Name: name, CreatedAt: lo.FromPtr(repo.Metadata.CreationTimestamp), Generation: lo.FromPtr(repo.Metadata.Generation)}
		if revision.Generation == 0 {
			revision.Version = lo.FromPtr(repo.Metadata.ResourceVersion)
		}
		snapshot.Repositories = append(snapshot.Repositories, revision)
	}
	for i, config := range configs {
		if config == nil || !hasFirmwareCredentials(config) {
			continue
		}
		auth, err := resolveFirmwareCredentials(ctx, config)
		if err != nil {
			return nil, fmt.Errorf("firmware Repository %q has unavailable credentials", binding.Sources[i].Repository)
		}
		binding.Sources[i].Auth = auth
	}
	snapshot.Binding, err = firmwaretransport.Canonicalize(binding)
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func hasFirmwareCredentials(config *domain.HttpConfig) bool {
	return config.Username != nil || config.Password != nil || config.Token != nil || config.TlsCrt != nil || config.TlsKey != nil
}

func resolveFirmwareCredentials(ctx context.Context, config *domain.HttpConfig) (*firmwaretransport.Auth, error) {
	if (config.Username == nil) != (config.Password == nil) || (config.TlsCrt == nil) != (config.TlsKey == nil) ||
		(config.Username != nil && config.Token != nil) {
		return nil, errors.New("incomplete or conflicting Repository credentials")
	}
	auth := &firmwaretransport.Auth{Username: lo.FromPtr(config.Username)}
	for _, field := range []struct {
		ciphertext *string
		plaintext  *string
	}{
		{config.Password, &auth.Password}, {config.Token, &auth.Token},
		{config.TlsCrt, &auth.TLSCrt}, {config.TlsKey, &auth.TLSKey},
	} {
		if field.ciphertext == nil {
			continue
		}
		data, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(*field.ciphertext))
		if err != nil || len(data) == 0 {
			return nil, errors.New("Repository credential could not be resolved")
		}
		*field.plaintext = string(data)
	}
	return auth, nil
}
