package registryconfig_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/systemd"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/userutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCRIORegistryPreparationAndRollback(t *testing.T) {
	for _, tc := range []struct {
		name string
		http bool
		err  error
	}{
		{name: "When policy changes it should reload after installing or restoring it", http: true},
		{name: "When requesting a reload fails it should preserve the prepared policy for the pull", http: true, err: errors.New("reload rejected")},
		{name: "When only CA changes it should prepare trust without reloading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			policy := filepath.Join(root, consts.ContainersPolicyAggregatePath)
			firstCA := testCA(t, "first")
			nextCA := testCA(t, "next")
			const sharedEndpoint = "images.example.com:5000"
			cert := filepath.Join(root, caPath(sharedEndpoint))
			empty := &v1beta1.DeviceSpec{}
			makeSpec := func(ca []byte, insecure bool, consumer v1beta1.RegistryConfigConsumerType, shared bool) *v1beta1.DeviceSpec {
				access := fmt.Sprintf(`{"scope":"first","consumers":[{"type":%q}]}`, consumer)
				if shared {
					access += `,{"scope":"second","consumers":[{"type":"container"}]}`
				}
				return spec(t, fmt.Sprintf(`{"name":"registry:%[1]s","type":"registry","registry":"%[1]s","scheme":"https","skipServerVerification":%t,"ca.crt":%q,"access":[%s]}`, sharedEndpoint, insecure, base64.StdEncoding.EncodeToString(ca), access))
			}
			const notInstalled = ""
			var observed []string
			systemdMgr := systemd.NewMockManager(gomock.NewController(t))
			if tc.http {
				systemdMgr.EXPECT().RequestReload(gomock.Any(), "crio.service").DoAndReturn(func(context.Context, string) error {
					data, err := os.ReadFile(policy)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					observed = append(observed, string(data))
					return tc.err
				}).Times(4)
			}
			mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithCRIRuntime(
				func(context.Context, *v1beta1.DeviceSpec) (*client.CRIRuntimeInfo, error) {
					return &client.CRIRuntimeInfo{Name: client.CRIRuntimeCRIO}, nil
				}, systemdMgr, log.NewPrefixLogger("test")))
			t.Cleanup(func() { require.NoError(t, mgr.Cleanup()) })
			ctx := t.Context()
			current := makeSpec(firstCA, tc.http, v1beta1.HelmImage, true)
			require.NoError(t, mgr.BeforeUpdate(ctx, empty, current))
			assertSystemFile(t, cert, firstCA)
			var installed string
			if tc.http {
				data, err := os.ReadFile(policy)
				require.NoError(t, err)
				installed = string(data)
				require.Contains(t, installed, sharedEndpoint)
				require.Equal(t, []string{installed}, observed)
			} else {
				require.NoFileExists(t, policy)
			}
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			one := makeSpec(firstCA, tc.http, v1beta1.Container, false)
			inode := statFile(t, cert)
			require.NoError(t, mgr.BeforeUpdate(ctx, current, one))
			require.True(t, os.SameFile(inode, statFile(t, cert)))
			if tc.http {
				require.Equal(t, []string{installed}, observed)
			}
			changed := makeSpec(nextCA, false, v1beta1.HelmImage, false)
			require.NoError(t, mgr.BeforeUpdate(ctx, current, changed))
			assertSystemFile(t, cert, nextCA)
			require.NoFileExists(t, policy)
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			assertSystemFile(t, cert, firstCA)
			if tc.http {
				require.Equal(t, []string{installed, notInstalled, installed}, observed)
			} else {
				require.Empty(t, observed)
			}
			require.NoError(t, mgr.BeforeUpdate(ctx, current, empty))
			require.NoError(t, syncError(mgr.Sync(ctx, empty)))
			require.NoFileExists(t, cert)
			require.NoFileExists(t, policy)
			if tc.http {
				require.Equal(t, []string{installed, notInstalled, installed, notInstalled}, observed)
			} else {
				require.Empty(t, observed)
			}
		})
	}
}

func TestCRIOPolicyRecoveryAfterInterruptedMutation(t *testing.T) {
	const policy = consts.ContainersPolicyAggregatePath
	for _, tc := range []struct {
		name              string
		withdraw          bool
		published         bool
		pendingWithdrawal bool
		authoredHandover  bool
		syncWithdrawal    bool
	}{
		{name: "When publication stops before writing it should abandon unused policy without reloading"},
		{name: "When publication stops after writing it should activate the pending policy once", published: true},
		{name: "When removal stops after unlinking it should activate the withdrawal once", withdraw: true},
		{name: "When preparation withdraws a pending publication it should reload after an interrupted unlink", withdraw: true, pendingWithdrawal: true},
		{name: "When sync withdraws a pending publication it should reload after an interrupted unlink", withdraw: true, pendingWithdrawal: true, syncWithdrawal: true},
		{name: "When an authored handover withdraws a pending publication it should reload after an interrupted unlink", withdraw: true, pendingWithdrawal: true, authoredHandover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			path := filepath.Join(root, policy)
			factory := fileio.NewReadWriterFactory(root)
			var reloads int
			systemdMgr := systemd.NewMockManager(gomock.NewController(t))
			systemdMgr.EXPECT().RequestReload(gomock.Any(), "crio.service").DoAndReturn(func(context.Context, string) error {
				reloads++
				return nil
			}).AnyTimes()
			runtime := registryconfig.WithCRIRuntime(func(context.Context, *v1beta1.DeviceSpec) (*client.CRIRuntimeInfo, error) {
				return &client.CRIRuntimeInfo{Name: client.CRIRuntimeCRIO}, nil
			}, systemdMgr, log.NewPrefixLogger("test"))
			empty := &v1beta1.DeviceSpec{}
			withPolicy := spec(t, `{"name":"registry:example.com","type":"registry","registry":"example.com","scheme":"http","skipServerVerification":false,"access":[{"scope":"app","consumers":[{"type":"helm-image"}]}]}`)
			current, desired := empty, withPolicy
			ctx := t.Context()
			interrupted := errors.New("interrupted registry change")
			if tc.withdraw {
				current, desired = withPolicy, empty
				if tc.authoredHandover {
					desired = withAuthored(t, &v1beta1.DeviceSpec{}, v1beta1.FileSpec{Path: policy})
				}
				publishFactory := factory
				if tc.pendingWithdrawal {
					publishFactory = func(user v1beta1.Username) (fileio.ReadWriter, error) {
						rw, err := factory(user)
						return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
							if name == "outputs.json" && reloads > 0 {
								return interrupted
							}
							return write()
						}}, err
					}
				}
				mgr := registryconfig.NewManager(publishFactory, dataDir, runtime)
				err := syncError(mgr.Sync(ctx, current))
				if tc.pendingWithdrawal {
					require.ErrorIs(t, err, interrupted)
				} else {
					require.NoError(t, err)
				}
				require.FileExists(t, path)
				require.Equal(t, 1, reloads)
				reloads = 0
			}
			reconcile := func(mgr registryconfig.Manager) error {
				if tc.syncWithdrawal {
					return syncError(mgr.Sync(ctx, desired))
				}
				return mgr.BeforeUpdate(ctx, current, desired)
			}
			breaking := registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
				rw, err := factory(user)
				return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
					if tc.withdraw || filepath.Join(dir, name) != policy {
						return write()
					}
					if tc.published {
						require.NoError(t, write())
					}
					return interrupted
				}, remove: func(dir, name string, unlink func() error) error {
					require.NoError(t, unlink())
					if tc.withdraw && filepath.Join(dir, name) == policy {
						return interrupted
					}
					return nil
				}}, err
			}, dataDir, runtime)
			require.ErrorIs(t, reconcile(breaking), interrupted)
			require.Zero(t, reloads)

			restarted := registryconfig.NewManager(factory, dataDir, runtime)
			switch {
			case tc.published:
				inode := statFile(t, path)
				require.NoError(t, restarted.BeforeUpdate(ctx, current, desired))
				require.True(t, os.SameFile(inode, statFile(t, path)))
				require.Equal(t, 1, reloads)
			case tc.withdraw:
				require.NoFileExists(t, path)
				require.NoError(t, reconcile(restarted))
				require.Equal(t, 1, reloads)
			default:
				desired = empty
				require.NoError(t, restarted.BeforeUpdate(ctx, current, desired))
				require.Zero(t, reloads)
			}
			beforeSync := reloads
			require.NoError(t, syncError(restarted.Sync(ctx, desired)))
			require.Equal(t, beforeSync, reloads)
		})
	}
}

func TestCRIORegistrySyncEndpoint(t *testing.T) {
	_, root := trustFixture(t)
	factory := fileio.NewReadWriterFactory(root)
	rw, err := factory(v1beta1.CurrentProcessUsername)
	require.NoError(t, err)
	ctx := t.Context()
	logger := log.NewPrefixLogger("test")
	ctrl := gomock.NewController(t)
	exec := executer.NewMockExecuter(ctrl)
	systemdMgr := systemd.NewMockManager(ctrl)
	cri := client.NewCRI(logger, exec, rw, poll.Config{})
	mgr := registryconfig.NewManager(factory, dataDir, registryconfig.WithCRIRuntime(
		dependency.NewCRIRuntimeResolver(logger, factory, cri), systemdMgr, logger))

	const liveConfig = "runtime-endpoint: unix:///run/live-cri.sock\n"
	const preparedConfig = "runtime-endpoint: unix:///run/desired-cri.sock\n"
	require.NoError(t, rw.WriteFile(client.DefaultCRIConfigPath, []byte(liveConfig), 0o600))
	const registry = `{"name":"registry:%[1]s","type":"registry","registry":"%[1]s","scheme":"http","skipServerVerification":false,"access":[{"scope":"app","consumers":[{"type":"helm-image"}]}]}`
	committed := spec(t, fmt.Sprintf(registry, "committed.example.com"))
	withAuthored(t, committed, v1beta1.FileSpec{Path: client.DefaultCRIConfigPath, Content: "runtime-endpoint: unix:///run/committed-cri.sock\n"})
	desired := spec(t, fmt.Sprintf(registry, "desired.example.com"))
	withAuthored(t, desired, v1beta1.FileSpec{Path: client.DefaultCRIConfigPath, Content: preparedConfig})

	probe := func(wantConfig string) *gomock.Call {
		return exec.EXPECT().ExecuteWithContext(gomock.Any(), "crictl", "--config", gomock.Any(), "version").DoAndReturn(func(_ context.Context, _ string, args ...string) (string, string, int) {
			if wantConfig == liveConfig {
				require.Equal(t, client.DefaultCRIConfigPath, args[1])
			} else {
				require.NotEqual(t, client.DefaultCRIConfigPath, args[1])
			}
			data, err := rw.ReadFile(args[1])
			require.NoError(t, err)
			require.Equal(t, wantConfig, string(data))
			return "RuntimeName: cri-o\n", "", 0
		})
	}
	gomock.InOrder(
		probe(preparedConfig), systemdMgr.EXPECT().RequestReload(ctx, "crio.service"),
		probe(preparedConfig),
		probe(liveConfig), systemdMgr.EXPECT().RequestReload(ctx, "crio.service"),
	)
	require.NoError(t, mgr.BeforeUpdate(ctx, committed, desired))
	require.NoError(t, syncError(mgr.Sync(ctx, desired)))
	require.NoError(t, syncError(mgr.Sync(ctx, committed)))
}

func TestHelmImageRegistryRuntime(t *testing.T) {
	const helmImage = `{"name":"registry:images.example.com","type":"registry","registry":"images.example.com","scheme":%q,"skipServerVerification":false,"access":[{"scope":"team/image","authentication":{"authType":"docker","username":%q,"password":%q},"consumers":[{"type":"helm-image","user":"root"}]}]}`
	const container = `{"name":"registry:quay.io:5000","type":"registry","registry":"quay.io:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":%q,"password":%q},"consumers":[{"type":"container"}]}]}`
	const chart = `{"name":"registry:charts.example.com","type":"registry","registry":"charts.example.com","scheme":"http","skipServerVerification":false,"access":[{"scope":"","consumers":[{"type":"helm-chart"}]}]}`
	const runtimeEndpoint = "unix:///run/selected-cri.sock"
	const otherEndpoint = "unix:///run/other-cri.sock"
	for _, tc := range []struct {
		name          string
		scheme        string
		runtime       string
		imageEndpoint string
		unreachable   bool
		wantError     string
	}{
		{name: "When a first Helm image needs native settings it should detect the configured CRI-O endpoint", scheme: "http", runtime: client.CRIRuntimeCRIO},
		{name: "When both endpoints match it should detect the configured image runtime", scheme: "http", runtime: client.CRIRuntimeCRIO, imageEndpoint: runtimeEndpoint},
		{name: "When the endpoints differ it should reject required native settings", scheme: "http", imageEndpoint: otherEndpoint, wantError: "image-endpoint differs from runtime-endpoint"},
		{name: "When the runtime is unreachable it should reject required native settings", scheme: "http", unreachable: true, wantError: "detect CRI runtime"},
		{name: "When the runtime name is unknown it should reject required native settings", scheme: "http", runtime: "unknown", wantError: "unsupported CRI runtime"},
		{name: "When a first Helm image needs native settings it should detect the configured containerd endpoint", scheme: "http", runtime: client.CRIRuntimeContainerd},
		{name: "When only credentials are needed it should stage auth without probing the runtime", scheme: "https", imageEndpoint: otherEndpoint},
		{name: "When only chart and Podman contexts are present it should not query CRI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			factory := fileio.NewReadWriterFactory(root)
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			criConfig := "runtime-endpoint: " + runtimeEndpoint + "\n"
			if tc.imageEndpoint != "" {
				criConfig += "image-endpoint: " + tc.imageEndpoint + "\n"
			}
			mockExec := executer.NewMockExecuter(gomock.NewController(t))
			if tc.runtime != "" || tc.unreachable {
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "crictl", "--config", gomock.Any(), "version").DoAndReturn(
					func(_ context.Context, _ string, args ...string) (string, string, int) {
						require.NotEqual(t, client.DefaultCRIConfigPath, args[1])
						data, err := rw.ReadFile(args[1])
						require.NoError(t, err)
						require.Equal(t, criConfig, string(data))
						if tc.unreachable {
							return "", "runtime unavailable", 1
						}
						return "RuntimeName: " + tc.runtime + "\n", "", 0
					})
			}
			logger := log.NewPrefixLogger("test")
			cri := client.NewCRI(logger, mockExec, rw, poll.Config{})
			const rootHome = "/root"
			require.NoError(t, os.Mkdir(filepath.Join(root, rootHome), 0o700))
			lookup := func(user v1beta1.Username) (userutil.Account, error) {
				if user != v1beta1.RootUsername {
					return fixtureAccount(user)
				}
				account, err := fixtureAccount(v1beta1.CurrentProcessUsername)
				account.HomeDir = rootHome
				return account, err
			}
			mgr := registryconfig.NewManager(factory, dataDir,
				registryconfig.WithAccountLookup(lookup), registryconfig.WithCRIRuntime(dependency.NewCRIRuntimeResolver(logger, factory, cri), nil, logger))
			t.Cleanup(func() { require.NoError(t, mgr.Cleanup()) })

			containerUser, containerPassword := rand.Text(), rand.Text()
			containerResource := fmt.Sprintf(container, containerUser, containerPassword)
			current := spec(t, containerResource, chart)
			if tc.wantError != "" {
				// The failed update must leave the independent approved outputs intact.
				require.NoError(t, syncError(mgr.Sync(t.Context(), current)))
			}
			username, password := rand.Text(), rand.Text()
			desired := current
			if tc.scheme != "" {
				desired = spec(t, containerResource, chart, fmt.Sprintf(helmImage, tc.scheme, username, password))
			}
			withAuthored(t, desired, v1beta1.FileSpec{Path: client.DefaultCRIConfigPath, Content: criConfig})
			err = mgr.BeforeUpdate(t.Context(), current, desired)
			if tc.wantError != "" {
				require.ErrorIs(t, err, deviceerrors.ErrInvalidConfigResource)
				require.ErrorContains(t, err, tc.wantError)
				assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"quay.io:5000": containerUser + ":" + containerPassword})
				require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))
				return
			}
			require.NoError(t, err)
			require.True(t, mgr.StagedTransport().HelmCharts["charts.example.com"].PlainHTTP)
			if tc.scheme != "" {
				staged, ok := mgr.StagedPath(consts.RootContainersAuthPath)
				require.True(t, ok)
				assertAuth(t, staged, map[string]string{"images.example.com/team/image": username + ":" + password})
				staged, ok = mgr.StagedPath(live(processHome))
				require.True(t, ok)
				assertAuth(t, staged, map[string]string{"quay.io:5000": containerUser + ":" + containerPassword})
				if tc.scheme == "https" || tc.runtime == client.CRIRuntimeContainerd {
					require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))
				}
				if tc.runtime == client.CRIRuntimeContainerd {
					require.FileExists(t, filepath.Join(root, "/etc/containerd/flightctl-certs.d/images.example.com/hosts.toml"))
				}
			}
		})
	}
}
