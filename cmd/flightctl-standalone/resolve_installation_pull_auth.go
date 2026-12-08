package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	authconfig "github.com/containers/image/v5/pkg/docker/config"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

const (
	installationRegistry = "registry.redhat.io"
	apiConfigPath        = "/etc/flightctl/flightctl-api/config.yaml"
	installationAuthPath = "/run/flightctl/installation-pull-auth.json"
)

func NewResolveInstallationPullAuthCommand(configPath, authPath string) *cobra.Command {
	return &cobra.Command{
		Use:          "resolve-installation-pull-auth",
		Short:        "Prepare the installation registry credential for the API service",
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return resolveInstallationPullAuth(configPath, authPath, cmd.OutOrStdout())
		},
	}
}

func resolveInstallationPullAuth(configPath, authPath string, diagnostics io.Writer) error {
	data, err := os.ReadFile(configPath) //nolint:gosec // The API configuration path is set by the service.
	if err != nil {
		return fmt.Errorf("read API configuration: %w", err)
	}
	var cfg struct {
		RegistryCredentials config.RegistryCredentialsConfig `json:"registryCredentials"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return errors.New("parse API registry credential configuration")
	}
	seed := cfg.RegistryCredentials.Seed
	if !seed.Enabled {
		return nil
	}
	if seed.Source.SecretRef != nil || seed.Source.AuthFile == nil || *seed.Source.AuthFile != authPath {
		return errors.New("the configured installation auth file must match the runtime path")
	}

	if err := os.Remove(authPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear installation pull auth: %w", err)
	}

	ctx := &types.SystemContext{AuthFilePath: os.Getenv("REGISTRY_AUTH_FILE")}
	creds, err := authconfig.GetCredentials(ctx, installationRegistry)
	if err != nil || creds.Username == "" || creds.Password == "" {
		_, _ = fmt.Fprintln(diagnostics, "Warning: Installation registry credential unavailable for registry.redhat.io")
		return nil
	}
	return writeInstallationPullAuth(authPath, creds)
}

func writeInstallationPullAuth(path string, creds types.DockerAuthConfig) error {
	type authEntry struct {
		Auth string `json:"auth"`
	}
	document := struct {
		Auths map[string]authEntry `json:"auths"`
	}{
		Auths: map[string]authEntry{
			installationRegistry: {Auth: base64.StdEncoding.EncodeToString([]byte(creds.Username + ":" + creds.Password))},
		},
	}

	file, err := os.CreateTemp(filepath.Dir(path), ".installation-pull-auth-*")
	if err != nil {
		return fmt.Errorf("create installation pull auth: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := file.Chmod(0o600)
	if writeErr == nil {
		writeErr = json.NewEncoder(file).Encode(document)
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write installation pull auth: %w", err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("publish installation pull auth: %w", err)
	}
	return nil
}
