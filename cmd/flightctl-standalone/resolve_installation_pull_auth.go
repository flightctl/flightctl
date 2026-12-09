package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	authconfig "github.com/containers/image/v5/pkg/docker/config"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

const (
	installationRegistry     = "registry.redhat.io"
	apiConfigPath            = "/etc/flightctl/flightctl-api/config.yaml"
	installationAuthSecret   = "flightctl-installation-pull-auth"
	installationAuthPath     = "/run/secrets/" + installationAuthSecret
	installationAuthMountEnv = "/run/flightctl-api/installation-pull-auth.env"
)

func NewResolveInstallationPullAuthCommand(configPath, podmanPath, mountEnvPath string) *cobra.Command {
	return &cobra.Command{
		Use:          "resolve-installation-pull-auth",
		Short:        "Prepare the installation registry credential for the API service",
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return resolveInstallationPullAuth(cmd.Context(), configPath, podmanPath, mountEnvPath, cmd.OutOrStdout())
		},
	}
}

func resolveInstallationPullAuth(ctx context.Context, configPath, podmanPath, mountEnvPath string, diagnostics io.Writer) error {
	if err := os.Remove(mountEnvPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear installation pull auth mount: %w", err)
	}
	if err := exec.CommandContext(ctx, podmanPath, "secret", "rm", "--ignore", installationAuthSecret).Run(); err != nil {
		return fmt.Errorf("clear installation pull auth secret: %w", err)
	}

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
	if seed.Source.SecretRef != nil || seed.Source.AuthFile == nil || *seed.Source.AuthFile != installationAuthPath {
		return errors.New("the configured installation auth file must match the Podman secret mount")
	}

	creds, err := authconfig.GetCredentials(&types.SystemContext{AuthFilePath: os.Getenv("REGISTRY_AUTH_FILE")}, installationRegistry)
	if err != nil || creds.Username == "" || creds.Password == "" {
		_, _ = fmt.Fprintln(diagnostics, "Warning: Installation registry credential unavailable for registry.redhat.io")
		return nil
	}
	if err := createInstallationPullAuthSecret(ctx, podmanPath, creds); err != nil {
		return err
	}
	mount := fmt.Sprintf("FLIGHTCTL_INSTALLATION_PULL_AUTH_SECRET=--secret=%s,type=mount,mode=0600\n", installationAuthSecret)
	if err := os.WriteFile(mountEnvPath, []byte(mount), 0o600); err != nil {
		return fmt.Errorf("configure installation pull auth mount: %w", err)
	}
	return nil
}

func createInstallationPullAuthSecret(ctx context.Context, podmanPath string, creds types.DockerAuthConfig) error {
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

	payload, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode installation pull auth secret: %w", err)
	}
	cmd := exec.CommandContext(ctx, podmanPath, "secret", "create", installationAuthSecret, "-")
	cmd.Stdin = bytes.NewReader(payload)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("create installation pull auth secret: %w", err)
	}
	return nil
}
