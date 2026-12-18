package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/internal/util/validation"
)

// RegistryCredentialsConfig configures installation credential acquisition.
type RegistryCredentialsConfig struct {
	Seed RegistrySeedConfig `json:"seed"`
}

// RegistrySeedConfig configures installation credential acquisition for Repository seeding.
type RegistrySeedConfig struct {
	Enabled    bool               `json:"enabled"`
	Source     RegistrySeedSource `json:"source,omitempty"`
	Registries []string           `json:"registries,omitempty"`
}

// RegistriesToSeed returns the validated allowlist, defaulting to the Red Hat registry for an omitted list.
func (c RegistrySeedConfig) RegistriesToSeed() ([]string, error) {
	const field = "registryCredentials.seed.registries"
	if c.Registries == nil {
		return []string{"registry.redhat.io"}, nil
	}
	if len(c.Registries) == 0 {
		return nil, fmt.Errorf("%s must include at least one registry", field)
	}
	seen := make(map[string]struct{}, len(c.Registries))
	for i, registry := range c.Registries {
		if registry != strings.ToLower(registry) || len(validation.ValidateHostIPOrFQDNWithOptionalPort(&registry, field)) != 0 {
			return nil, fmt.Errorf("%s[%d] must be a lowercase registry host or IP address with an optional port", field, i)
		}
		if _, ok := seen[registry]; ok {
			return nil, fmt.Errorf("%s[%d] duplicates another registry", field, i)
		}
		seen[registry] = struct{}{}
	}
	return c.Registries, nil
}

// RegistrySeedSource identifies the Secret or auth file used for acquisition.
type RegistrySeedSource struct {
	SecretRef *RegistrySeedSecretRef `json:"secretRef,omitempty"`
	AuthFile  *string                `json:"authFile,omitempty"`
}

// RegistrySeedSecretRef identifies one key in a namespaced Secret.
type RegistrySeedSecretRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key"`
}

func (c *RegistryCredentialsConfig) validate() error {
	if c == nil || !c.Seed.Enabled {
		return nil
	}
	source := c.Seed.Source
	if (source.SecretRef == nil) == (source.AuthFile == nil) {
		return errors.New("registryCredentials.seed.source requires exactly one of secretRef or authFile")
	}
	if ref := source.SecretRef; ref != nil {
		if strings.TrimSpace(ref.Namespace) == "" || strings.TrimSpace(ref.Name) == "" || strings.TrimSpace(ref.Key) == "" {
			return errors.New("registryCredentials.seed.source.secretRef requires nonblank namespace, name, and key")
		}
	} else if strings.TrimSpace(*source.AuthFile) == "" {
		return errors.New("registryCredentials.seed.source.authFile must be nonblank")
	}
	_, err := c.Seed.RegistriesToSeed()
	return err
}
