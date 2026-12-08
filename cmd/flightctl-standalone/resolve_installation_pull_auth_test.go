package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/api_server/registryseed"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const testPullAuthRegistry = "registry.redhat.io"

func TestResolveInstallationPullAuth(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disabledConfig string
		input          string
		helper         string
		overrideAuth   bool
		wantAuth       string
		wantWarning    bool
	}{
		{
			name:           "When seeding is omitted it should skip auth lookup",
			disabledConfig: "{}\n",
			input:          `invalid JSON`,
		},
		{
			name:           "When seeding is disabled it should skip auth lookup",
			disabledConfig: "registryCredentials: {seed: {enabled: false}}\n",
			input:          `invalid JSON`,
		},
		{
			name:     "When rootful file auth contains several registries it should export only the target",
			input:    `{"auths":{"registry.redhat.io":{"auth":"` + testEncodedAuth("service:registry-token") + `"},"quay.io":{"auth":"` + testEncodedAuth("other:other-token") + `"}}}`,
			wantAuth: "service:registry-token",
		},
		{
			name:     "When registry auth is helper-backed it should export the resolved pair",
			input:    `{"credHelpers":{"registry.redhat.io":"flightctl-test"}}`,
			helper:   "read -r registry\n[ \"$1\" = get ] && [ \"$registry\" = registry.redhat.io ] || exit 1\nprintf '%s' '{\"Username\":\"helper-user\",\"Secret\":\"helper-token\"}'\n",
			wantAuth: "helper-user:helper-token",
		},
		{
			name:         "When the service specifies REGISTRY_AUTH_FILE it should take precedence",
			input:        testRegistryAuth("override:registry-token"),
			overrideAuth: true,
			wantAuth:     "override:registry-token",
		},
		{
			name:        "When only unrelated user or repository auth exists it should clear stale output",
			input:       `{"auths":{"registry.redhat.io/some-project":{"auth":"` + testEncodedAuth("project:token") + `"}}}`,
			wantWarning: true,
		},
		{
			name:        "When host auth is missing it should clear stale output",
			wantWarning: true,
		},
		{
			name:        "When host auth is malformed it should clear stale output",
			input:       `{"auths":{"registry.redhat.io":{"auth":"bad-secret!"}}}`,
			wantWarning: true,
		},
		{
			name:        "When host auth is incomplete it should clear stale output",
			input:       testRegistryAuth("service:"),
			wantWarning: true,
		},
		{
			name:        "When the credential helper fails it should warn without printing the helper response",
			input:       `{"credHelpers":{"registry.redhat.io":"flightctl-test"}}`,
			helper:      "printf '%s' 'bad-secret!'\nexit 1\n",
			wantWarning: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath, outputPath, authFile := pullAuthFixture(t)
			mountEnv := filepath.Join(filepath.Dir(outputPath), "installation-pull-auth.env")
			if tc.disabledConfig != "" {
				require.NoError(t, os.WriteFile(configPath, []byte(tc.disabledConfig), 0o600))
			}
			require.NoError(t, os.WriteFile(outputPath, []byte(testRegistryAuth("stale:stale-token")), 0o600))
			require.NoError(t, os.WriteFile(mountEnv, []byte("stale\n"), 0o600))
			if tc.overrideAuth {
				require.NoError(t, os.WriteFile(authFile, []byte(testRegistryAuth("default:default-token")), 0o600))
				authFile = filepath.Join(t.TempDir(), "auth.json")
				t.Setenv("REGISTRY_AUTH_FILE", authFile)
			}
			if tc.input != "" {
				require.NoError(t, os.WriteFile(authFile, []byte(tc.input), 0o600))
			}
			if tc.helper != "" {
				helperDir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(helperDir, "docker-credential-flightctl-test"), []byte("#!/bin/sh\n"+tc.helper), 0o700))
				t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}

			var diagnostics bytes.Buffer
			cmd := NewResolveInstallationPullAuthCommand(configPath, outputPath, mountEnv)
			cmd.SetArgs([]string{})
			cmd.SetOut(&diagnostics)
			require.NoError(t, cmd.Execute())
			if tc.wantWarning {
				require.Contains(t, diagnostics.String(), "Installation registry credential unavailable")
				require.NotContains(t, diagnostics.String(), "bad-secret!")
			} else {
				require.Empty(t, diagnostics.String())
			}
			if tc.wantAuth == "" {
				_, err := os.Lstat(outputPath)
				require.ErrorIs(t, err, os.ErrNotExist)
				_, err = os.Lstat(mountEnv)
				require.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			info, err := os.Stat(outputPath)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular())
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			data, err := os.ReadFile(outputPath)
			require.NoError(t, err)
			require.JSONEq(t, testRegistryAuth(tc.wantAuth), string(data))
			mount, err := os.ReadFile(mountEnv)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("FLIGHTCTL_INSTALLATION_PULL_AUTH_MOUNT=--volume=%s:%s:ro,Z\n", outputPath, outputPath), string(mount))
		})
	}
}

func TestResolveInstallationPullAuthCannotClearStaleOutput(t *testing.T) {
	configPath, outputPath, _ := pullAuthFixture(t)
	require.NoError(t, os.Mkdir(outputPath, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outputPath, "leftover"), nil, 0o600))
	mountEnv := filepath.Join(filepath.Dir(outputPath), "installation-pull-auth.env")
	cmd := NewResolveInstallationPullAuthCommand(configPath, outputPath, mountEnv)
	cmd.SetArgs([]string{})
	require.ErrorContains(t, cmd.Execute(), "clear installation pull auth")
	require.NoFileExists(t, mountEnv)
}

func TestInstallationPullAuthStartupHandoff(t *testing.T) {
	configPath, outputPath, authFile := pullAuthFixture(t)
	outputPath = filepath.Join(filepath.Dir(outputPath), "flightctl", filepath.Base(outputPath))
	mountEnv := filepath.Join(filepath.Dir(configPath), "installation-pull-auth.env")
	serviceConfigPath := filepath.Join(filepath.Dir(configPath), "service-config.yaml")
	serviceConfig := `global:
  baseDomain: flightctl.example
  auth:
    type: none
    insecureSkipTlsVerify: true
service:
  rateLimit:
    enabled: true
db:
  type: builtin
registryCredentials:
  seed:
    enabled: true
`
	require.NoError(t, os.WriteFile(serviceConfigPath, []byte(serviceConfig), 0o600))
	render := NewRenderTemplateCommand()
	render.SetArgs([]string{
		"--config", serviceConfigPath,
		"--input-file", "../../deploy/podman/flightctl-api/flightctl-api-config/config.yaml.template",
		"--output-file", configPath,
	})
	require.NoError(t, render.Execute())
	rendered, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(rendered), "authFile: /run/flightctl/installation-pull-auth.json")
	// Map the mounted container path to a temporary host path for this test.
	rendered = []byte(strings.Replace(string(rendered), "/run/flightctl/installation-pull-auth.json", outputPath, 1))
	require.NoError(t, os.WriteFile(configPath, rendered, 0o600))
	var cfg struct {
		RegistryCredentials config.RegistryCredentialsConfig `json:"registryCredentials"`
	}
	require.NoError(t, yaml.Unmarshal(rendered, &cfg))
	seed := cfg.RegistryCredentials.Seed
	logger := logrus.New()
	newK8SClient := func() (k8sclient.K8SClient, error) {
		t.Fatal("the Quadlet auth-file source must not use Kubernetes")
		return nil, nil
	}
	startup := func() {
		t.Helper()
		cmd := NewResolveInstallationPullAuthCommand(configPath, outputPath, mountEnv)
		cmd.SetArgs([]string{})
		require.NoError(t, cmd.Execute())
	}
	for _, password := range []string{"first-token", "rotated-token"} {
		require.NoError(t, os.WriteFile(authFile, []byte(testRegistryAuth("service:"+password)), 0o600))
		startup()
		got := registryseed.ResolveStartup(t.Context(), seed, newK8SClient, logger)
		require.NotNil(t, got)
		require.Equal(t, "service", got.Username)
		require.Equal(t, password, got.Password)
	}
	require.NoError(t, os.Remove(authFile))
	startup()
	require.Nil(t, registryseed.ResolveStartup(t.Context(), seed, newK8SClient, logger))
	require.NoFileExists(t, outputPath)
	require.NoFileExists(t, mountEnv)
}

func pullAuthFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "rootful-home")
	runtime := filepath.Join(root, "rootful-runtime")
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("DOCKER_CONFIG", filepath.Join(home, ".docker"))
	t.Setenv("REGISTRY_AUTH_FILE", "")

	// Isolate the resolver from credential helpers configured on the test host.
	userConfig := filepath.Join(home, ".config", "containers")
	require.NoError(t, os.MkdirAll(userConfig, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(userConfig, "registries.conf"), []byte("credential-helpers = [\"containers-auth.json\"]\n"), 0o600))
	authFile := filepath.Join(runtime, "containers", "auth.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(authFile), 0o700))
	unrelatedAuthFile := filepath.Join(root, "rootless-runtime", "containers", "auth.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelatedAuthFile), 0o700))
	require.NoError(t, os.WriteFile(unrelatedAuthFile, []byte(testRegistryAuth("unrelated:token")), 0o600))

	configPath := filepath.Join(root, "config.yaml")
	outputPath := filepath.Join(root, "installation-pull-auth.json")
	config := fmt.Sprintf("registryCredentials:\n  seed:\n    enabled: true\n    source:\n      authFile: %q\n", outputPath)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	return configPath, outputPath, authFile
}

func testRegistryAuth(pair string) string {
	return fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, testPullAuthRegistry, testEncodedAuth(pair))
}

func testEncodedAuth(pair string) string {
	return base64.StdEncoding.EncodeToString([]byte(pair))
}
