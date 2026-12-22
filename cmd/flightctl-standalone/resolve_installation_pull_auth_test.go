package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/registryseed"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const testPullAuthRegistry = "registry.redhat.io"

func TestMain(m *testing.M) {
	if !runInstallationAuthLookupProcess() {
		os.Exit(m.Run())
	}
}

func TestResolveInstallationPullAuth(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disabledConfig string
		input          string
		helper         string
		overrideAuth   bool
		wantUser       string
		wantPassword   string
	}{
		{
			name:           "When seeding is omitted it should publish an empty secret",
			disabledConfig: "{}\n",
			input:          testRegistryAuth("service:registry-token"),
		},
		{
			name:           "When seeding is disabled it should publish an empty secret",
			disabledConfig: "registryCredentials: {seed: {enabled: false}}\n",
			input:          testRegistryAuth("service:registry-token"),
		},
		{
			name:         "When rootful file auth contains several registries it should export only the target",
			input:        `{"auths":{"registry.redhat.io":{"auth":"` + testEncodedAuth("service:registry-token") + `"},"quay.io":{"auth":"` + testEncodedAuth("other:other-token") + `"}}}`,
			wantUser:     "service",
			wantPassword: "registry-token",
		},
		{
			name:         "When registry auth is helper-backed it should export the resolved pair",
			input:        `{"credHelpers":{"registry.redhat.io":"flightctl-test"}}`,
			helper:       "read -r registry\n[ \"$1\" = get ] && [ \"$registry\" = registry.redhat.io ] || exit 1\nprintf '%s' '{\"Username\":\"helper-user\",\"Secret\":\"helper-token\"}'\n",
			wantUser:     "helper-user",
			wantPassword: "helper-token",
		},
		{
			name:         "When the service specifies REGISTRY_AUTH_FILE it should take precedence",
			input:        testRegistryAuth("override:registry-token"),
			overrideAuth: true,
			wantUser:     "override",
			wantPassword: "registry-token",
		},
		{
			name:  "When only unrelated user or repository auth exists it should publish an empty secret",
			input: `{"auths":{"registry.redhat.io/some-project":{"auth":"` + testEncodedAuth("project:token") + `"}}}`,
		},
		{
			name: "When host auth is missing it should publish an empty secret",
		},
		{
			name:  "When host auth is malformed it should publish an empty secret",
			input: `{"auths":{"registry.redhat.io":{"auth":"bad-secret!"}}}`,
		},
		{
			name:  "When host auth is incomplete it should publish an empty secret",
			input: testRegistryAuth("service:"),
		},
		{
			name:   "When the credential helper fails it should publish an empty secret",
			input:  `{"credHelpers":{"registry.redhat.io":"flightctl-test"}}`,
			helper: "printf '%s' 'bad-secret!'\nexit 1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath, secretPath, authFile, podmanPath := pullAuthFixture(t)
			if tc.disabledConfig != "" {
				require.NoError(t, os.WriteFile(configPath, []byte(tc.disabledConfig), 0o600))
			}
			require.NoError(t, os.WriteFile(secretPath, []byte(testRegistryAuth("stale:stale-token")), 0o600))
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
				require.NoError(t, os.WriteFile(filepath.Join(helperDir, "docker-credential-flightctl-test"), []byte("#!/bin/sh\n"+tc.helper), 0o700)) //nolint:gosec // The credential helper fixture must be executable.
				t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}

			cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
			cmd.SetArgs([]string{})
			require.NoError(t, cmd.Execute())
			want := `{"auths":{}}`
			if tc.wantUser != "" {
				want = fmt.Sprintf(`{"auths":{%q:{"username":%q,"password":%q}}}`, testPullAuthRegistry, tc.wantUser, tc.wantPassword)
			}
			data, err := os.ReadFile(secretPath)
			require.NoError(t, err)
			require.JSONEq(t, want, string(data))
		})
	}
}

func TestResolveInstallationPullAuthPodmanFailure(t *testing.T) {
	for _, stage := range []string{"rm", "create"} {
		t.Run(stage, func(t *testing.T) {
			configPath, secretPath, _, podmanPath := pullAuthFixture(t)
			t.Setenv("TEST_PODMAN_FAILURE", stage)
			require.NoError(t, os.WriteFile(secretPath, []byte(testRegistryAuth("stale:stale-token")), 0o600))
			require.NoError(t, os.WriteFile(configPath, []byte("{}\n"), 0o600))
			cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
			var output bytes.Buffer
			cmd.SetArgs([]string{})
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			require.ErrorContains(t, cmd.Execute(), "installation pull auth secret")
			require.NotContains(t, output.String(), "raw-podman-error")
			if stage == "create" {
				require.NoFileExists(t, secretPath)
			}
		})
	}
}

func TestResolveInstallationPullAuthContinuesAfterHelperTimeout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux process-group cancellation")
	}
	configPath, secretPath, authFile, podmanPath := pullAuthFixture(t)
	config := `registryCredentials:
  seed:
    enabled: true
    registries: [registry.redhat.io, blocked.example.com, quay.io]
    source:
      authFile: /run/secrets/flightctl-installation-pull-auth
`
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	input := fmt.Sprintf(`{"auths":{"registry.redhat.io":{"auth":%q},"quay.io":{"auth":%q}},"credHelpers":{"blocked.example.com":"flightctl-test"}}`,
		testEncodedAuth("registry:before"), testEncodedAuth("quay:after"))
	require.NoError(t, os.WriteFile(authFile, []byte(input), 0o600))

	helperDir := t.TempDir()
	pidFile := filepath.Join(helperDir, "helper.pid")
	t.Setenv("TEST_HELPER_PID", pidFile)
	t.Setenv("PATH", helperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	helper := "#!/bin/sh\nset -eu\nread -r registry || [ -n \"$registry\" ]\n[ \"$1\" = get ] && [ \"$registry\" = blocked.example.com ]\nprintf '%s\\n' \"$$\" > \"$TEST_HELPER_PID\"\nexec sleep 30\n"
	require.NoError(t, os.WriteFile(filepath.Join(helperDir, "docker-credential-flightctl-test"), []byte(helper), 0o700)) //nolint:gosec // The credential helper fixture must be executable.

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.ExecuteContext(ctx))
	payload, err := os.ReadFile(secretPath)
	require.NoError(t, err)
	require.JSONEq(t, `{"auths":{"registry.redhat.io":{"username":"registry","password":"before"},"quay.io":{"username":"quay","password":"after"}}}`, string(payload))

	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	statPath := filepath.Join("/proc", strings.TrimSpace(string(pid)), "stat")
	require.Eventually(t, func() bool {
		stat, err := os.ReadFile(statPath)
		return os.IsNotExist(err) || (err == nil && strings.Contains(string(stat), ") Z "))
	}, 2*time.Second, 20*time.Millisecond, "the timed-out helper must stop")
}

func TestResolveInstallationPullAuthRejectsEmptyRegistryList(t *testing.T) {
	configPath, secretPath, _, podmanPath := pullAuthFixture(t)
	config := `registryCredentials:
  seed:
    enabled: true
    registries: []
    source:
      authFile: /run/secrets/flightctl-installation-pull-auth
`
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	require.NoError(t, os.WriteFile(secretPath, []byte(testRegistryAuth("stale:stale-token")), 0o600))
	cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
	cmd.SetArgs([]string{})
	require.ErrorContains(t, cmd.Execute(), "registryCredentials.seed.registries must include at least one registry")
	require.NoFileExists(t, secretPath)
}

func TestResolveInstallationPullAuthRemove(t *testing.T) {
	configPath, secretPath, _, podmanPath := pullAuthFixture(t)
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, os.WriteFile(secretPath, []byte(testRegistryAuth("service:registry-token")), 0o600))
	for range 2 {
		cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
		cmd.SetArgs([]string{"--rm"})
		require.NoError(t, cmd.Execute())
		require.NoFileExists(t, secretPath)
	}
}

func TestInstallationPullAuthStartupHandoff(t *testing.T) {
	configPath, secretPath, authFile, podmanPath := pullAuthFixture(t)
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
    registries: [missing.example.com, registry.example.com:5000, quay.io]
`
	require.NoError(t, os.WriteFile(serviceConfigPath, []byte(serviceConfig), 0o600))
	render := NewRenderTemplateCommand()
	render.SetArgs([]string{
		"--config", serviceConfigPath,
		"--input-file", "../../deploy/podman/flightctl-worker/flightctl-worker-config/config.yaml.template",
		"--output-file", configPath,
	})
	require.NoError(t, render.Execute())
	rendered, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(rendered), "authFile: /run/secrets/flightctl-installation-pull-auth")
	var cfg struct {
		RegistryCredentials config.RegistryCredentialsConfig `json:"registryCredentials"`
	}
	require.NoError(t, yaml.Unmarshal(rendered, &cfg))
	seed := cfg.RegistryCredentials.Seed
	// The fixture's Podman command exposes stored data at this path.
	seed.Source.AuthFile = &secretPath
	var diagnostics bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&diagnostics)
	newK8SClient := func() (k8sclient.K8SClient, error) {
		t.Fatal("the Quadlet auth-file source must not use Kubernetes")
		return nil, nil
	}
	startup := func() {
		t.Helper()
		cmd := NewResolveInstallationPullAuthCommand(configPath, podmanPath)
		cmd.SetArgs([]string{})
		require.NoError(t, cmd.Execute())
	}
	for _, password := range []string{"first-token", "rotated-token"} {
		input := fmt.Sprintf(`{"auths":{
			"registry.redhat.io":{"auth":%q},
			"registry.example.com:5000":{"auth":%q},
			"quay.io":{"auth":%q}
		}}`, testEncodedAuth("other:unlisted"), testEncodedAuth("service:"+password), testEncodedAuth("quay:quay-token"))
		require.NoError(t, os.WriteFile(authFile, []byte(input), 0o600))
		startup()
		payload, err := os.ReadFile(secretPath)
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"auths":{
			"registry.example.com:5000":{"username":"service","password":%q},
			"quay.io":{"username":"quay","password":"quay-token"}
		}}`, password), string(payload))

		diagnostics.Reset()
		got := registryseed.ResolveStartup(t.Context(), seed, newK8SClient, logger)
		require.Len(t, got, 2)
		require.Equal(t, "service", got["registry.example.com:5000"].Username)
		require.Equal(t, password, got["registry.example.com:5000"].Password)
		require.Equal(t, "quay-token", got["quay.io"].Password)
		require.Contains(t, diagnostics.String(), "no usable credential for missing.example.com")
	}
	require.NoError(t, os.Remove(authFile))
	startup()
	diagnostics.Reset()
	require.Empty(t, registryseed.ResolveStartup(t.Context(), seed, newK8SClient, logger))
	require.Contains(t, diagnostics.String(), "no usable credential for registry.example.com:5000")
	require.Contains(t, diagnostics.String(), "no usable credential for quay.io")
}

func pullAuthFixture(t *testing.T) (configPath, secretPath, authFile, podmanPath string) {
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
	authFile = filepath.Join(runtime, "containers", "auth.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(authFile), 0o700))
	unrelatedAuthFile := filepath.Join(root, "rootless-runtime", "containers", "auth.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelatedAuthFile), 0o700))
	require.NoError(t, os.WriteFile(unrelatedAuthFile, []byte(testRegistryAuth("unrelated:token")), 0o600))

	configPath = filepath.Join(root, "config.yaml")
	secretPath = filepath.Join(root, "podman-secret.json")
	podmanPath = filepath.Join(root, "podman")
	t.Setenv("TEST_PODMAN_SECRET", secretPath)
	t.Setenv("TEST_PODMAN_FAILURE", "")
	config := "registryCredentials:\n  seed:\n    enabled: true\n    source:\n      authFile: /run/secrets/flightctl-installation-pull-auth\n"
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	script := `#!/bin/sh
set -eu
[ "$#" = 4 ] && [ "$1" = secret ] || exit 2
if [ "$2" = "$TEST_PODMAN_FAILURE" ]; then
    printf '%s\n' 'raw-podman-error' >&2
    exit 125
fi
case "$2" in
    rm)
        [ "$3" = --ignore ] && [ "$4" = flightctl-installation-pull-auth ] || exit 2
        rm -f -- "$TEST_PODMAN_SECRET"
        ;;
    create)
        [ "$3" = flightctl-installation-pull-auth ] && [ "$4" = - ] || exit 2
        [ ! -e "$TEST_PODMAN_SECRET" ]
        cat > "$TEST_PODMAN_SECRET"
        ;;
    *) exit 2 ;;
esac
`
	require.NoError(t, os.WriteFile(podmanPath, []byte(script), 0o700)) //nolint:gosec // The Podman fixture must be executable.
	return configPath, secretPath, authFile, podmanPath
}

func testRegistryAuth(pair string) string {
	return fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, testPullAuthRegistry, testEncodedAuth(pair))
}

func testEncodedAuth(pair string) string {
	return base64.StdEncoding.EncodeToString([]byte(pair))
}
