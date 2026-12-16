package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"

	authconfig "github.com/containers/image/v5/pkg/docker/config"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

const (
	workerConfigPath       = "/etc/flightctl/flightctl-worker/config.yaml"
	installationAuthSecret = "flightctl-installation-pull-auth"
	installationAuthPath   = "/run/secrets/" + installationAuthSecret
)

func NewResolveInstallationPullAuthCommand(configPath, podmanPath string) *cobra.Command {
	var remove bool
	cmd := &cobra.Command{
		Use:          "resolve-installation-pull-auth",
		Short:        "Prepare installation registry credentials for the worker",
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remove {
				return removeInstallationPullAuthSecret(cmd.Context(), podmanPath)
			}
			return resolveInstallationPullAuth(cmd.Context(), configPath, podmanPath)
		},
	}
	cmd.Flags().BoolVar(&remove, "rm", false, "Remove the installation pull auth secret")
	return cmd
}

func resolveInstallationPullAuth(ctx context.Context, configPath, podmanPath string) error {
	if err := removeInstallationPullAuthSecret(ctx, podmanPath); err != nil {
		return err
	}

	data, err := os.ReadFile(configPath) //nolint:gosec // The worker configuration path is set by the service.
	if err != nil {
		return fmt.Errorf("read worker configuration: %w", err)
	}
	var cfg struct {
		RegistryCredentials config.RegistryCredentialsConfig `json:"registryCredentials"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return errors.New("parse API registry credential configuration")
	}
	type authEntry struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	// The Quadlet always mounts the secret, even when there is no credential to seed.
	document := struct {
		Auths map[string]authEntry `json:"auths"`
	}{Auths: make(map[string]authEntry)}
	if seed := cfg.RegistryCredentials.Seed; seed.Enabled {
		if seed.Source.SecretRef != nil || seed.Source.AuthFile == nil || *seed.Source.AuthFile != installationAuthPath {
			return errors.New("the configured installation auth file must match the Podman secret mount")
		}
		registries, err := seed.RegistriesToSeed()
		if err != nil {
			return err
		}
		authContext := &types.SystemContext{AuthFilePath: os.Getenv("REGISTRY_AUTH_FILE")}
		for _, registry := range registries {
			creds, err := authconfig.GetCredentials(authContext, registry)
			// The worker's reader reports unavailable entries when it resolves the secret.
			if err == nil && creds.Username != "" && creds.Password != "" {
				document.Auths[registry] = authEntry{Username: creds.Username, Password: creds.Password}
			}
		}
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

func removeInstallationPullAuthSecret(ctx context.Context, podmanPath string) error {
	if err := exec.CommandContext(ctx, podmanPath, "secret", "rm", "--ignore", installationAuthSecret).Run(); err != nil {
		return fmt.Errorf("clear installation pull auth secret: %w", err)
	}
	return nil
}
