package dependency

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type stagedConfig struct {
	generated map[string]string
	transport client.RegistryTransport
	managed   func(string) (bool, error)
	stage     func(v1beta1.Username, []byte) (string, error)
}

func (src stagedConfig) StagedTransport() client.RegistryTransport {
	return src.transport
}

func (src stagedConfig) StagedPath(path string) (string, bool) {
	staged, ok := src.generated[path]
	return staged, ok
}

func (src stagedConfig) StageAuthoredAuth(user v1beta1.Username, data []byte) (string, error) {
	return src.stage(user, data)
}

func (src stagedConfig) IsManagedAuth(path string) (bool, error) {
	if src.managed == nil {
		return false, nil
	}
	return src.managed(path)
}

func TestHelmPullAuth(t *testing.T) {
	const chartRef = "oci://charts.example.com/team/chart:1.0.0"
	const authored = "{ \"auths\": {} }\n"
	stageErr := errors.New("cannot stage authored auth")
	provenanceErr := errors.New("cannot read registry journal")
	for _, tc := range []struct {
		name                         string
		liveHelm, generated, managed bool
		withdrawLiveHelm             bool
		authoredPaths                []string
		err                          error
		want                         string
	}{
		{name: "When Helm auth is staged it should win over live Helm auth", liveHelm: true, generated: true, want: "staged"},
		{name: "When live Helm auth is withdrawn it should recheck the unmanaged fallback", liveHelm: true, withdrawLiveHelm: true, want: consts.HelmRegistryConfigPath},
		{name: "When legacy root container auth is unmanaged it should be available as fallback", want: consts.RootContainersAuthPath},
		{name: "When root container auth is managed it should never serve the chart", managed: true},
		{name: "When fallback provenance is unreadable it should fail closed", err: provenanceErr},
		{name: "When both paths are authored it should prefer authored Helm bytes", generated: true, authoredPaths: []string{consts.HelmRegistryConfigPath, consts.RootContainersAuthPath}, want: "staged"},
		{name: "When only root container auth is authored it should override staged and live Helm files", liveHelm: true, generated: true, authoredPaths: []string{consts.RootContainersAuthPath}, want: "staged"},
		{name: "When authored staging fails it should fail before executing Helm", generated: true, authoredPaths: []string{consts.RootContainersAuthPath}, err: stageErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := fileio.NewReadWriterFactory(t.TempDir())
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			require.NoError(t, rw.WriteFile(consts.RootContainersAuthPath, []byte(`{"auths":{}}`), 0o600))
			if tc.liveHelm {
				require.NoError(t, rw.WriteFile(consts.HelmRegistryConfigPath, []byte(`{"auths":{}}`), 0o600))
			}
			const stagedPath = "/tmp/private/auth.json"
			generated := map[string]string{}
			if tc.generated {
				generated[consts.HelmRegistryConfigPath] = stagedPath
				require.NoError(t, rw.WriteFile(stagedPath, []byte(`{"auths":{}}`), 0o600))
			}
			source := stagedConfig{generated: generated, managed: func(path string) (bool, error) {
				require.Equal(t, consts.RootContainersAuthPath, path)
				if tc.err == provenanceErr {
					return false, tc.err
				}
				return tc.managed, nil
			}, stage: func(user v1beta1.Username, data []byte) (string, error) {
				require.Equal(t, v1beta1.CurrentProcessUsername, user)
				require.Equal(t, authored, string(data))
				if tc.err == stageErr {
					return "", tc.err
				}
				return stagedPath, rw.WriteFile(stagedPath, data, 0o600)
			}}
			desired := &v1beta1.DeviceSpec{}
			if len(tc.authoredPaths) != 0 {
				files := make([]v1beta1.FileSpec, 0, len(tc.authoredPaths))
				for i, path := range tc.authoredPaths {
					content := authored
					if i > 0 {
						content = "lower-priority bytes"
					}
					files = append(files, v1beta1.FileSpec{Path: path, Content: content})
				}
				desired = createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{createInlineConfigProvider(t, "authored", files)})
			}
			logger := log.NewPrefixLogger("test")
			resolver := NewPullConfigResolver(logger, factory, WithGeneratedConfigSource(source))
			t.Cleanup(resolver.Cleanup)
			resolver.BeforeUpdate(desired)
			options := resolver.Options(PullConfigSpec{
				Paths: []string{consts.HelmRegistryConfigPath, consts.RootContainersAuthPath}, OptionFn: client.WithPullSecret,
				UseDeliveredRegistryConfig: true,
			})
			exec := executer.NewMockExecuter(gomock.NewController(t))
			args := []string{"pull", "oci://charts.example.com/team/chart", "--untar", "--destination", "/tmp/charts", "--version", "1.0.0"}
			if tc.err == nil {
				if tc.want == "staged" {
					exec.EXPECT().ExecuteWithContextFromDir(gomock.Any(), "", "helm", append(args, "--registry-config", stagedPath), gomock.Any()).Return("", "", 0)
				} else {
					pullArgs := args
					if tc.want != "" {
						pullArgs = append(pullArgs, "--registry-config", tc.want)
					}
					exec.EXPECT().ExecuteWithContext(gomock.Any(), "helm", pullArgs).Return("", "", 0)
				}
			}
			helm := client.NewHelm(logger, exec, rw, "/tmp", poll.Config{})
			err = helm.Pull(t.Context(), chartRef, "/tmp/charts", options()...)
			require.ErrorIs(t, err, tc.err)
			if tc.withdrawLiveHelm {
				require.NoError(t, rw.RemoveFile(consts.HelmRegistryConfigPath))
				exec.EXPECT().ExecuteWithContext(gomock.Any(), "helm", append(args, "--registry-config", consts.RootContainersAuthPath)).Return("", "", 0)
				require.NoError(t, helm.Pull(t.Context(), chartRef, "/tmp/charts", options()...))
			}
		})
	}
}

func TestPullConfigResolverGeneratedPathPrecedence(t *testing.T) {
	const live = "/home/example/.config/containers/auth.json"
	factory := fileio.NewReadWriterFactory(t.TempDir())
	rw, err := factory(v1beta1.CurrentProcessUsername)
	require.NoError(t, err)
	require.NoError(t, rw.WriteFile(live, []byte("on disk"), 0o600))
	source := stagedConfig{generated: make(map[string]string)}
	logger := log.NewPrefixLogger("test")
	resolver := NewPullConfigResolver(logger, factory, WithGeneratedConfigSource(source))
	t.Cleanup(resolver.Cleanup)
	resolver.BeforeUpdate(&v1beta1.DeviceSpec{})
	options := resolver.Options(PullConfigSpec{Paths: []string{live}, OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true})

	const image = "quay.io/example/private:latest"
	exec := executer.NewMockExecuter(gomock.NewController(t))
	podman := client.NewPodman(logger, exec, rw, poll.Config{BaseDelay: time.Millisecond, Factor: 1, MaxSteps: 1})
	assertPull := func(opts ClientOptsFn, path string) {
		t.Helper()
		exec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", []string{"pull", image, "--authfile", path}).Return("digest", "", 0)
		_, err := podman.Pull(t.Context(), image, opts()...)
		require.NoError(t, err)
	}
	assertPull(options, live)
	for _, stage := range []string{"/tmp/auth-first", "/tmp/auth-second"} {
		require.NoError(t, rw.WriteFile(stage, []byte(`{"auths":{}}`), 0o600))
		source.generated[live] = stage
		assertPull(options, stage)
	}
	otherContext := resolver.Options(PullConfigSpec{Paths: []string{live}, OptionFn: client.WithPullSecret})
	assertPull(otherContext, live)

	source.generated[live] = "/tmp/missing-auth"
	_, err = podman.Pull(t.Context(), image, options()...)
	require.ErrorContains(t, err, "required pull secret")

	resolver.BeforeUpdate(&v1beta1.DeviceSpec{})
	delete(source.generated, live)
	assertPull(options, live)
}

func TestPullConfigResolverStagedRegistryTransport(t *testing.T) {
	const image = "registry.example.com:5000/app:v1"
	staged := client.RegistryTransport{Insecure: map[string]bool{"registry.example.com:5000": true}}
	for _, tc := range []struct {
		name      string
		transport client.RegistryTransport
		specs     []PullConfigSpec
		noSource  bool
		args      []string
	}{
		{
			name: "When a container pull uses generated configuration it should pass the staged transport", transport: staged,
			specs: []PullConfigSpec{{OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true}},
			args:  []string{"--tls-verify=false"},
		},
		{
			name: "When a pull does not use generated configuration it should not pass the staged transport", transport: staged,
			specs: []PullConfigSpec{{Paths: []string{"/etc/ostree/auth.json"}, OptionFn: client.WithPullSecret}},
		},
		{
			name: "When nothing is staged it should pass no transport", specs: []PullConfigSpec{{OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true}},
		},
		{
			name: "When no generated source is configured it should pass no transport", noSource: true,
			specs: []PullConfigSpec{{OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewPrefixLogger("test")
			factory := fileio.NewReadWriterFactory(t.TempDir())
			var opts []PullConfigResolverOption
			if !tc.noSource {
				opts = append(opts, WithGeneratedConfigSource(stagedConfig{transport: tc.transport}))
			}
			resolver := NewPullConfigResolver(logger, factory, opts...)
			t.Cleanup(resolver.Cleanup)
			resolver.BeforeUpdate(&v1beta1.DeviceSpec{})

			mockExec := executer.NewMockExecuter(gomock.NewController(t))
			hostRW, err := fileio.NewReadWriterFactory("")(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			podman := client.NewPodman(logger, mockExec, hostRW, poll.Config{BaseDelay: time.Millisecond, Factor: 1, MaxSteps: 1})
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", append([]string{"pull", image}, tc.args...)).Return("digest", "", 0)
			_, err = podman.Pull(t.Context(), image, resolver.Options(tc.specs...)()...)
			require.NoError(t, err)
		})
	}
}

func TestContainerPullConfigLeavesDiskOnlyFallbackToTheRuntime(t *testing.T) {
	const primary = "/home/workload/.config/containers/auth.json"
	const fallback = "/home/workload/.docker/config.json"
	factory := fileio.NewReadWriterFactory(t.TempDir())
	rw, err := factory(v1beta1.CurrentProcessUsername)
	require.NoError(t, err)
	require.NoError(t, rw.WriteFile(fallback, []byte(`{"auths":{}}`), 0o600))
	resolver := NewPullConfigResolver(log.NewPrefixLogger("test"), factory)
	resolver.BeforeUpdate(&v1beta1.DeviceSpec{})
	require.Empty(t, resolver.Options(PullConfigSpec{Paths: []string{primary, fallback}, OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true})())
}

func TestContainerPullAuthoredPrecedence(t *testing.T) {
	const primary = "/home/workload/.config/containers/auth.json"
	const fallback = "/home/workload/.docker/config.json"
	const body = "{ \"auths\": {} }\n"
	const user = v1beta1.Username("workload")
	stageErr := errors.New("staging unavailable")
	for _, tc := range []struct {
		name, authoredPath string
		stagingError       error
	}{
		{name: "When an exact path aliases the primary it should stage authored bytes", authoredPath: "/home/workload/.config/./containers/auth.json"},
		{name: "When only a later candidate is authored it should win over cached and generated auth", authoredPath: fallback},
		{name: "When authored staging fails it should return the error instead of pulling with generated auth", authoredPath: fallback, stagingError: stageErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewPrefixLogger("test")
			factory := fileio.NewReadWriterFactory(t.TempDir())
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			require.NoError(t, rw.WriteFile(primary, []byte("old auth"), 0o600))
			stage := filepath.Join(t.TempDir(), "auth.json")
			source := stagedConfig{generated: make(map[string]string), stage: func(owner v1beta1.Username, data []byte) (string, error) {
				require.Equal(t, user, owner)
				require.Equal(t, body, string(data))
				if tc.stagingError != nil {
					return "", tc.stagingError
				}
				return stage, os.WriteFile(stage, data, 0o600)
			}}
			resolver := NewPullConfigResolver(logger, factory, WithGeneratedConfigSource(source))
			t.Cleanup(resolver.Cleanup)
			options := resolver.Options(PullConfigSpec{Paths: []string{primary, fallback}, OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true, User: user})
			resolver.BeforeUpdate(&v1beta1.DeviceSpec{})
			require.Len(t, options(), 1) // Cache the old primary file.
			source.generated[primary] = "/tmp/generated.json"
			resolver.BeforeUpdate(createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "authored", []v1beta1.FileSpec{{Path: tc.authoredPath, Content: body}}),
			}))
			mockExec := executer.NewMockExecuter(gomock.NewController(t))
			hostRW, err := fileio.NewReadWriterFactory("")(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			podman := client.NewPodman(logger, mockExec, hostRW, poll.Config{BaseDelay: time.Millisecond, Factor: 1, MaxSteps: 1})
			const image = "quay.io/example/private:latest"
			if tc.stagingError == nil {
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", []string{"pull", image, "--authfile", stage}).Return("digest", "", 0)
			}
			_, err = podman.Pull(t.Context(), image, options()...)
			if tc.stagingError == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.stagingError)
			}
		})
	}
}

func TestOSPullAuth(t *testing.T) {
	const image = "quay.io/systems/os:latest"
	const authored = "{ \"auths\": {} }\n"
	stageErr := errors.New("cannot stage OS auth")
	for _, tc := range []struct {
		name                        string
		authored, generated, exists bool
		stageErr                    error
	}{
		{name: "When scoped OS auth is staged it should pass the staged file", generated: true, exists: true},
		{name: "When staged OS auth is gone it should fail instead of using default auth", generated: true},
		{name: "When OS auth is authored it should pass its original bytes instead of generated auth", authored: true, generated: true, exists: true},
		{name: "When authored OS auth cannot be staged it should fail without generated fallback", authored: true, generated: true, stageErr: stageErr},
		{name: "When there is no OS auth it should preserve default Podman behavior"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := log.NewPrefixLogger("test")
			staged := filepath.Join(t.TempDir(), "generated.json")
			if tc.generated && tc.exists {
				require.NoError(t, os.WriteFile(staged, []byte(`{"auths":{}}`), 0o600))
			}
			source := stagedConfig{generated: make(map[string]string)}
			if tc.generated {
				source.generated[consts.OSTreeAuthPath] = staged
			}
			authoredPath := filepath.Join(t.TempDir(), "authored.json")
			source.stage = func(owner v1beta1.Username, data []byte) (string, error) {
				require.True(t, tc.authored)
				require.Equal(t, v1beta1.CurrentProcessUsername, owner)
				require.Equal(t, authored, string(data))
				if tc.stageErr != nil {
					return "", tc.stageErr
				}
				return authoredPath, os.WriteFile(authoredPath, data, 0o600)
			}
			rooted := fileio.NewReadWriterFactory(t.TempDir())
			resolver := NewPullConfigResolver(log, rooted, WithGeneratedConfigSource(source))
			t.Cleanup(resolver.Cleanup)
			desired := &v1beta1.DeviceSpec{}
			if tc.authored {
				desired = createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
					createInlineConfigProvider(t, "authored", []v1beta1.FileSpec{{Path: "/etc/ostree/./auth.json", Content: authored}}),
				})
			}
			resolver.BeforeUpdate(desired)
			opts := resolver.Options(PullConfigSpec{
				Paths: []string{consts.OSTreeAuthPath}, OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true,
			})
			exec := executer.NewMockExecuter(gomock.NewController(t))
			rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
			podman := client.NewPodman(log, exec, rw, poll.Config{BaseDelay: time.Millisecond, Factor: 1, MaxSteps: 1})
			args := []string{"pull", image}
			if tc.authored {
				args = append(args, "--authfile", authoredPath)
			} else if tc.generated {
				args = append(args, "--authfile", staged)
			}
			missing := tc.generated && !tc.exists && !tc.authored
			if tc.stageErr == nil && !missing {
				exec.EXPECT().ExecuteWithContext(gomock.Any(), "podman", args).Return("digest", "", 0)
			}
			_, err := podman.Pull(t.Context(), image, opts()...)
			switch {
			case tc.stageErr != nil:
				require.ErrorIs(t, err, tc.stageErr)
			case missing:
				require.ErrorContains(t, err, "required pull secret")
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestPullConfigResolver_Options(t *testing.T) {
	tests := []struct {
		name                 string
		deviceSpec           *v1beta1.DeviceSpec
		authPath             string
		setupOnDiskAuth      func(fileio.ReadWriter)
		expectedFound        bool
		expectTmpFileCleanup bool
	}{
		{
			name: "inline auth found in device spec",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"registry.redhat.io":{"username":"user","password":"pass"}}}`,
					},
				}),
			}),
			authPath:             "/etc/containers/auth.json",
			expectedFound:        true,
			expectTmpFileCleanup: true,
		},
		{
			name: "multiple config providers - auth found in second provider",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "other-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/other/config.yaml",
						Content: "some: config",
					},
				}),
				createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"quay.io":{"username":"test","password":"secret"}}}`,
					},
				}),
			}),
			authPath:             "/etc/containers/auth.json",
			expectedFound:        true,
			expectTmpFileCleanup: true,
		},
		{
			name: "no inline auth - on-disk file exists",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "other-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/other/config.json",
						Content: `{"other": "config"}`,
					},
				}),
			}),
			authPath: "/etc/containers/auth.json",
			setupOnDiskAuth: func(rw fileio.ReadWriter) {
				err := rw.WriteFile("/etc/containers/auth.json", []byte(`{"auths":{"on-disk.registry":{"auth":"disktoken"}}}`), 0644)
				if err != nil {
					panic(err)
				}
			},
			expectedFound: true,
		},
		{
			name: "no inline auth - on-disk file does not exist",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "other-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/other/file.txt",
						Content: "content",
					},
				}),
			}),
			authPath:      "/etc/containers/auth.json",
			expectedFound: false,
		},
		{
			name:          "nil device config",
			deviceSpec:    &v1beta1.DeviceSpec{Config: nil},
			authPath:      "/etc/containers/auth.json",
			expectedFound: false,
		},
		{
			name: "empty config providers",
			deviceSpec: &v1beta1.DeviceSpec{
				Config: &[]v1beta1.ConfigProviderSpec{},
			},
			authPath: "/etc/containers/auth.json",
			setupOnDiskAuth: func(rw fileio.ReadWriter) {
				err := rw.WriteFile("/etc/containers/auth.json", []byte(`{"auths":{"empty-config.registry":{"auth":"emptytoken"}}}`), 0644)
				if err != nil {
					panic(err)
				}
			},
			expectedFound: true,
		},
		{
			name: "multiple files in inline config - auth not found uses on-disk",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "system-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/systemd/system/myservice.service",
						Content: "[Unit]\nDescription=My Service",
					},
					{
						Path:    "/etc/hostname",
						Content: "myhost",
					},
				}),
			}),
			authPath: "/etc/containers/auth.json",
			setupOnDiskAuth: func(rw fileio.ReadWriter) {
				err := rw.WriteFile("/etc/containers/auth.json", []byte(`{"auths":{"fallback.registry":{"auth":"fallbacktoken"}}}`), 0644)
				if err != nil {
					panic(err)
				}
			},
			expectedFound: true,
		},
		{
			name: "inline content identical to on-disk uses on-disk path",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"same.registry":{"auth":"sametoken"}}}`,
					},
				}),
			}),
			authPath: "/etc/containers/auth.json",
			setupOnDiskAuth: func(rw fileio.ReadWriter) {
				err := rw.WriteFile("/etc/containers/auth.json", []byte(`{"auths":{"same.registry":{"auth":"sametoken"}}}`), 0644)
				if err != nil {
					panic(err)
				}
			},
			expectedFound:        true,
			expectTmpFileCleanup: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			tmpDir := t.TempDir()

			rw := fileio.NewReadWriter(
				fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
				fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
			)

			if tt.setupOnDiskAuth != nil {
				tt.setupOnDiskAuth(rw)
			}

			testLog := log.NewPrefixLogger("test")
			rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
				return rw, nil
			}

			resolver := NewPullConfigResolver(testLog, rwFactory)
			resolver.BeforeUpdate(tt.deviceSpec)

			var resolvedPath string
			optsFn := resolver.Options(PullConfigSpec{
				Paths: []string{tt.authPath},
				OptionFn: func(path string) client.ClientOption {
					resolvedPath = path
					return client.WithPullSecret(path)
				},
			})

			opts := optsFn()

			if !tt.expectedFound {
				require.Empty(opts)
				require.Empty(resolvedPath)
			} else {
				require.Len(opts, 1)
				require.NotEmpty(resolvedPath)

				content, err := rw.ReadFile(resolvedPath)
				require.NoError(err)
				require.NotEmpty(content)

				if tt.expectTmpFileCleanup {
					exists, err := rw.PathExists(resolvedPath)
					require.NoError(err)
					require.True(exists)

					resolver.Cleanup()

					exists, err = rw.PathExists(resolvedPath)
					require.NoError(err)
					require.False(exists, "temporary file should be removed after cleanup")
				} else {
					resolver.Cleanup()
					exists, err := rw.PathExists(resolvedPath)
					require.NoError(err)
					require.True(exists, "on-disk file should not be removed by cleanup")
				}
			}
		})
	}
}

func TestPullConfigResolver_AuthFromSpec(t *testing.T) {
	tests := []struct {
		name          string
		deviceSpec    *v1beta1.DeviceSpec
		authPath      string
		expectedAuth  string
		expectedFound bool
	}{
		{
			name: "auth found in first provider",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"registry.com":{"auth":"token123"}}}`,
					},
				}),
			}),
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  `{"auths":{"registry.com":{"auth":"token123"}}}`,
			expectedFound: true,
		},
		{
			name: "auth not found different path",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "registry-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/registries.conf",
						Content: "unqualified-search-registries = ['docker.io']",
					},
				}),
			}),
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  "",
			expectedFound: false,
		},
		{
			name: "nil config",
			deviceSpec: &v1beta1.DeviceSpec{
				Config: nil,
			},
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  "",
			expectedFound: false,
		},
		{
			name: "empty providers",
			deviceSpec: &v1beta1.DeviceSpec{
				Config: &[]v1beta1.ConfigProviderSpec{},
			},
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  "",
			expectedFound: false,
		},
		{
			name: "multiple providers - auth found in second",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "hostname-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/hostname",
						Content: "testhost",
					},
				}),
				createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"second.registry":{"password":"secret"}}}`,
					},
				}),
			}),
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  `{"auths":{"second.registry":{"password":"secret"}}}`,
			expectedFound: true,
		},
		{
			name: "multiple files in provider - auth found",
			deviceSpec: createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
				createInlineConfigProvider(t, "multi-config", []v1beta1.FileSpec{
					{
						Path:    "/etc/systemd/system/test.service",
						Content: "[Unit]\nDescription=Test",
					},
					{
						Path:    "/etc/containers/auth.json",
						Content: `{"auths":{"multi.registry":{"token":"abc123"}}}`,
					},
					{
						Path:    "/etc/motd",
						Content: "Welcome to the system",
					},
				}),
			}),
			authPath:      "/etc/containers/auth.json",
			expectedAuth:  `{"auths":{"multi.registry":{"token":"abc123"}}}`,
			expectedFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			tmpDir := t.TempDir()

			rw := fileio.NewReadWriter(
				fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
				fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
			)

			testLog := log.NewPrefixLogger("test")
			rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
				return rw, nil
			}

			resolver := NewPullConfigResolver(testLog, rwFactory).(*pullConfigResolver)
			resolver.BeforeUpdate(tt.deviceSpec)

			authFile, found := resolver.authored.File(tt.authPath)
			require.Equal(tt.expectedFound, found)
			if found {
				auth, err := authFile.ContentsDecoded()
				require.NoError(err)
				require.Equal(tt.expectedAuth, string(auth))
			}
		})
	}
}

func TestPullConfigResolver_Cleanup(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
	)

	testLog := log.NewPrefixLogger("test")
	rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
		return rw, nil
	}

	deviceSpec := createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
		createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
			{
				Path:    "/etc/containers/auth.json",
				Content: `{"auths":{"cleanup.test":{"auth":"token"}}}`,
			},
		}),
	})

	resolver := NewPullConfigResolver(testLog, rwFactory)
	resolver.BeforeUpdate(deviceSpec)

	var resolvedPath string
	optsFn := resolver.Options(PullConfigSpec{
		Paths: []string{"/etc/containers/auth.json"},
		OptionFn: func(path string) client.ClientOption {
			resolvedPath = path
			return client.WithPullSecret(path)
		},
	})

	opts := optsFn()
	require.Len(opts, 1)
	require.NotEmpty(resolvedPath)

	exists, err := rw.PathExists(resolvedPath)
	require.NoError(err)
	require.True(exists, "temp file should exist before cleanup")

	resolver.Cleanup()

	exists, err = rw.PathExists(resolvedPath)
	require.NoError(err)
	require.False(exists, "temp file should be removed after cleanup")
}

func TestPullConfigResolver_CacheInvalidation(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
	)

	testLog := log.NewPrefixLogger("test")
	rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
		return rw, nil
	}

	resolver := NewPullConfigResolver(testLog, rwFactory)

	spec1 := createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
		createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
			{
				Path:    "/etc/containers/auth.json",
				Content: `{"auths":{"v1":{"auth":"token1"}}}`,
			},
		}),
	})

	resolver.BeforeUpdate(spec1)

	var path1 string
	optsFn := resolver.Options(PullConfigSpec{
		Paths: []string{"/etc/containers/auth.json"},
		OptionFn: func(path string) client.ClientOption {
			path1 = path
			return client.WithPullSecret(path)
		},
	})
	optsFn()

	content1, err := rw.ReadFile(path1)
	require.NoError(err)
	require.Contains(string(content1), "v1")

	spec2 := createDeviceSpecWithInlineConfig([]v1beta1.ConfigProviderSpec{
		createInlineConfigProvider(t, "auth-config", []v1beta1.FileSpec{
			{
				Path:    "/etc/containers/auth.json",
				Content: `{"auths":{"v2":{"auth":"token2"}}}`,
			},
		}),
	})

	resolver.BeforeUpdate(spec2)

	var path2 string
	optsFn2 := resolver.Options(PullConfigSpec{
		Paths: []string{"/etc/containers/auth.json"},
		OptionFn: func(path string) client.ClientOption {
			path2 = path
			return client.WithPullSecret(path)
		},
	})
	optsFn2()

	content2, err := rw.ReadFile(path2)
	require.NoError(err)
	require.Contains(string(content2), "v2")

	resolver.Cleanup()
}

func TestPullConfigResolver_FallbackPaths(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
	)

	err := rw.WriteFile("/etc/fallback/auth.json", []byte(`{"auths":{"fallback":{"auth":"token"}}}`), 0644)
	require.NoError(err)

	testLog := log.NewPrefixLogger("test")
	rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
		return rw, nil
	}

	resolver := NewPullConfigResolver(testLog, rwFactory)
	resolver.BeforeUpdate(&v1beta1.DeviceSpec{})

	var resolvedPath string
	optsFn := resolver.Options(PullConfigSpec{
		Paths: []string{"/etc/primary/auth.json", "/etc/fallback/auth.json"},
		OptionFn: func(path string) client.ClientOption {
			resolvedPath = path
			return client.WithPullSecret(path)
		},
	})

	opts := optsFn()
	require.Len(opts, 1)
	require.Equal("/etc/fallback/auth.json", resolvedPath)

	resolver.Cleanup()
}

func TestPullConfigResolver_NoDesiredSpec(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
	)

	testLog := log.NewPrefixLogger("test")
	rwFactory := func(_ v1beta1.Username) (fileio.ReadWriter, error) {
		return rw, nil
	}

	resolver := NewPullConfigResolver(testLog, rwFactory)

	optsFn := resolver.Options(PullConfigSpec{
		Paths:    []string{"/etc/containers/auth.json"},
		OptionFn: client.WithPullSecret,
	})

	opts := optsFn()
	require.Empty(opts, "should return empty options when BeforeUpdate not called")
}

func createInlineConfigProvider(t *testing.T, name string, files []v1beta1.FileSpec) v1beta1.ConfigProviderSpec {
	t.Helper()
	var provider v1beta1.ConfigProviderSpec
	err := provider.FromInlineConfigProviderSpec(v1beta1.InlineConfigProviderSpec{
		Name:   name,
		Inline: files,
	})
	if err != nil {
		t.Fatalf("failed to create inline config provider: %v", err)
	}
	return provider
}

func createDeviceSpecWithInlineConfig(providers []v1beta1.ConfigProviderSpec) *v1beta1.DeviceSpec {
	return &v1beta1.DeviceSpec{
		Config: &providers,
	}
}
