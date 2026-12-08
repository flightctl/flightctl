package config

import (
	"errors"
	"strings"
)

// RegistryCredentialsConfig configures installation credential acquisition.
type RegistryCredentialsConfig struct {
	Seed RegistrySeedConfig `json:"seed"`
}

// RegistrySeedConfig configures acquisition at API process startup.
type RegistrySeedConfig struct {
	Enabled bool               `json:"enabled"`
	Source  RegistrySeedSource `json:"source,omitempty"`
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
	return nil
}
