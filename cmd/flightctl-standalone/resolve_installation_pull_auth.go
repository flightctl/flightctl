package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	authconfig "github.com/containers/image/v5/pkg/docker/config"
	"github.com/containers/image/v5/types"
	"github.com/containers/storage/pkg/reexec"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

const (
	workerConfigPath              = "/etc/flightctl/flightctl-worker/config.yaml"
	installationAuthSecret        = "flightctl-installation-pull-auth"
	installationAuthPath          = "/run/secrets/" + installationAuthSecret
	installationAuthLookupProcess = "flightctl-standalone-installation-auth-lookup"
	installationAuthLookupTimeout = 5 * time.Second
	installationAuthLookupBudget  = 15 * time.Second
)

type installationAuthEntry struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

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
		return errors.New("parse worker registry credential configuration")
	}
	// The Quadlet always mounts the secret, even when there is no credential to seed.
	document := struct {
		Auths map[string]installationAuthEntry `json:"auths"`
	}{Auths: make(map[string]installationAuthEntry)}
	if seed := cfg.RegistryCredentials.Seed; seed.Enabled {
		if seed.Source.SecretRef != nil || seed.Source.AuthFile == nil || *seed.Source.AuthFile != installationAuthPath {
			return errors.New("the configured installation auth file must match the Podman secret mount")
		}
		registries, err := seed.RegistriesToSeed()
		if err != nil {
			return err
		}
		lookupCtx, cancel := context.WithTimeout(ctx, installationAuthLookupBudget)
		defer cancel()
		for _, registry := range registries {
			if lookupCtx.Err() != nil {
				break
			}
			entry, err := lookupInstallationAuth(lookupCtx, registry)
			// Lookup failures leave the entry absent for the worker's reader to report.
			if err == nil && entry.Username != "" && entry.Password != "" {
				document.Auths[registry] = entry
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

func lookupInstallationAuth(ctx context.Context, registry string) (installationAuthEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, installationAuthLookupTimeout)
	defer cancel()

	// The auth library invokes credential helpers without a context. Run it in
	// a subprocess so cancellation also terminates helpers in its process group.
	cmd := executer.NewCommonExecuter().CommandContext(ctx, reexec.Self(), registry)
	cmd.Args[0] = installationAuthLookupProcess
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return installationAuthEntry{}, err
	}
	var entry installationAuthEntry
	err := json.Unmarshal(output.Bytes(), &entry)
	return entry, err
}

// runInstallationAuthLookupProcess handles private subprocess invocations before CLI dispatch.
func runInstallationAuthLookupProcess() bool {
	if os.Args[0] != installationAuthLookupProcess {
		return false
	}
	output, err := os.Stdout.Stat()
	if len(os.Args) != 2 || err != nil || output.Mode()&os.ModeNamedPipe == 0 {
		os.Exit(1)
	}
	ctx := &types.SystemContext{AuthFilePath: os.Getenv("REGISTRY_AUTH_FILE")}
	creds, err := authconfig.GetCredentials(ctx, os.Args[1])
	if err != nil {
		os.Exit(1)
	}
	entry := installationAuthEntry{Username: creds.Username, Password: creds.Password}
	if err := json.NewEncoder(os.Stdout).Encode(entry); err != nil {
		os.Exit(1)
	}
	return true
}

func removeInstallationPullAuthSecret(ctx context.Context, podmanPath string) error {
	if err := exec.CommandContext(ctx, podmanPath, "secret", "rm", "--ignore", installationAuthSecret).Run(); err != nil {
		return fmt.Errorf("clear installation pull auth secret: %w", err)
	}
	return nil
}
