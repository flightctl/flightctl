package registryconfig_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/systemd"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const containerdRoot = "/etc/containerd/flightctl-certs.d"

func TestContainerdRegistryOutputs(t *testing.T) {
	ca := testCA(t, "registry")
	for _, tc := range []struct {
		name         string
		host         string
		scheme       string
		skip         bool
		ca           []byte
		authored     []v1beta1.FileSpec
		wantServer   string
		wantCertFile bool
	}{
		{name: "When trust is required it should reference the CA in the explicit port directory", host: "registry.example.com:5000", scheme: "https", ca: ca, wantServer: "https://registry.example.com:5000", wantCertFile: true},
		{name: "When plain HTTP is required it should use the HTTP server without TLS options", host: "registry.example.com", scheme: "http", ca: ca, skip: true, wantServer: "http://registry.example.com"},
		{name: "When verification is relaxed it should retain HTTPS and set skip_verify", host: "registry.example.com", scheme: "https", skip: true, wantServer: "https://registry.example.com"},
		{name: "When Docker Hub needs trust it should keep its namespace and connect to the registry endpoint", host: "docker.io", scheme: "https", ca: ca, wantServer: "https://registry-1.docker.io", wantCertFile: true},
		{name: "When default TLS is sufficient it should leave runtime files alone", host: "registry.example.com", scheme: "https"},
		{name: "When CRI-O policy is authored it should still deliver containerd transport", host: "registry.example.com", scheme: "http", wantServer: "http://registry.example.com", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfPath}}},
		{name: "When a containerd hosts file is authored it should leave it alone", host: "registry.example.com", scheme: "http", authored: []v1beta1.FileSpec{{Path: containerdRoot + "/registry.example.com/hosts.toml"}}},
		{name: "When a CA is authored it should reference the sibling without replacing it", host: "registry.example.com", scheme: "https", ca: ca, wantServer: "https://registry.example.com", authored: []v1beta1.FileSpec{{Path: containerdRoot + "/registry.example.com/ca.crt"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, containerdRuntime(t))
			dir := filepath.Join(root, containerdRoot, tc.host)
			desired := spec(t, helmImageRegistry(tc.host, tc.scheme, tc.skip, tc.ca, "workloads/app"))
			if len(tc.authored) != 0 {
				withAuthored(t, desired, tc.authored...)
			}
			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			hosts, cert := filepath.Join(dir, "hosts.toml"), filepath.Join(dir, "ca.crt")
			var paths []string
			if tc.wantServer == "" {
				require.NoFileExists(t, hosts)
			} else {
				var want strings.Builder
				fmt.Fprintf(&want, "server = %q\ncapabilities = [\"pull\", \"resolve\"]\n", tc.wantServer)
				if tc.ca != nil && tc.scheme == "https" {
					want.WriteString("ca = \"ca.crt\"\n")
				}
				if tc.skip && tc.scheme == "https" {
					want.WriteString("skip_verify = true\n")
				}
				assertSystemFile(t, hosts, []byte(want.String()))
				paths = append(paths, filepath.Join(containerdRoot, tc.host, "hosts.toml"))
			}
			if tc.wantCertFile {
				assertSystemFile(t, cert, ca)
				paths = append(paths, filepath.Join(containerdRoot, tc.host, "ca.crt"))
			} else {
				require.NoFileExists(t, cert)
			}
			require.NoDirExists(t, filepath.Join(root, "/etc/containerd/certs.d"))
			require.NoFileExists(t, filepath.Join(root, "/etc/containerd/config.toml"))
			require.NoFileExists(t, filepath.Join(root, caPath(tc.host)))
			require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))
			adopted, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			require.ElementsMatch(t, paths, adopted)
		})
	}
}

func TestContainerdRegistryLifecycle(t *testing.T) {
	_, root := trustFixture(t)
	factory := fileio.NewReadWriterFactory(root)
	runtime := containerdRuntime(t)
	mgr := registryconfig.NewManager(factory, dataDir, runtime)
	ctx := t.Context()
	const host = "registry.example.com:5000"
	const other = "other.example.com"
	dir := filepath.Join(root, containerdRoot, host)
	hosts, cert := filepath.Join(dir, "hosts.toml"), filepath.Join(dir, "ca.crt")
	otherDir := filepath.Join(root, containerdRoot, other)
	firstCA, nextCA := testCA(t, "first"), testCA(t, "next")
	first := helmImageRegistry(host, "https", false, firstCA, "one/image", "two/image")
	otherRegistry := helmImageRegistry(other, "http", false, nil, "app")
	empty := &v1beta1.DeviceSpec{}
	caOnly := withAuthored(t, spec(t, first), v1beta1.FileSpec{Path: filepath.Join(containerdRoot, host, "hosts.toml")})
	require.NoError(t, syncError(mgr.Sync(ctx, caOnly)))
	require.NoFileExists(t, hosts)
	current := spec(t, first, otherRegistry)
	require.NoError(t, mgr.BeforeUpdate(ctx, caOnly, current))
	assertSystemFile(t, cert, firstCA)
	require.NoError(t, syncError(mgr.Sync(ctx, current)))
	require.NoError(t, mgr.AfterUpdate(ctx, current))
	hostsBefore, certBefore := statFile(t, hosts), statFile(t, cert)
	oneConsumer := spec(t, otherRegistry, helmImageRegistry(host, "https", false, firstCA, "two/image"))
	require.NoError(t, mgr.BeforeUpdate(ctx, current, oneConsumer))
	require.NoError(t, syncError(mgr.Sync(ctx, oneConsumer)))
	for path, before := range map[string]os.FileInfo{hosts: hostsBefore, cert: certBefore} {
		after := statFile(t, path)
		require.True(t, os.SameFile(before, after))
		require.Equal(t, before.ModTime(), after.ModTime())
	}

	pending := spec(t, helmImageRegistry(host, "https", true, nextCA, "two/image"), helmImageRegistry("new.example.com", "http", false, nil, "new/image"))
	require.NoError(t, mgr.BeforeUpdate(ctx, oneConsumer, pending))
	assertSystemFile(t, cert, nextCA)
	require.FileExists(t, filepath.Join(otherDir, "hosts.toml"))
	mgr = registryconfig.NewManager(factory, dataDir, runtime)
	require.NoError(t, syncError(mgr.Sync(ctx, oneConsumer)))
	assertSystemFile(t, cert, firstCA)
	data, err := os.ReadFile(hosts)
	require.NoError(t, err)
	require.NotContains(t, string(data), "skip_verify")
	require.NoDirExists(t, filepath.Join(root, containerdRoot, "new.example.com"))

	transportOnly := spec(t, helmImageRegistry(host, "http", false, nil, "two/image"))
	require.NoError(t, mgr.BeforeUpdate(ctx, oneConsumer, transportOnly))
	require.NoError(t, syncError(mgr.Sync(ctx, transportOnly)))
	require.NoFileExists(t, cert)
	require.NoDirExists(t, otherDir)
	require.FileExists(t, hosts)
	require.NoError(t, mgr.BeforeUpdate(ctx, transportOnly, empty))
	require.NoError(t, syncError(mgr.Sync(ctx, empty)))
	require.NoDirExists(t, dir)
}

func TestContainerdRegistryReturnsToDefaultTrustBeforePrefetch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scheme string
		skip   bool
		withCA bool
	}{
		{name: "When the registry switches from HTTP it should use default HTTPS", scheme: "http"},
		{name: "When certificate verification is enabled it should withdraw skip_verify", scheme: "https", skip: true},
		{name: "When the custom CA is removed it should withdraw both native files", scheme: "https", withCA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			factory := fileio.NewReadWriterFactory(root)
			mgr := registryconfig.NewManager(factory, dataDir, containerdRuntime(t))
			ctx := t.Context()
			const host = "registry.example.com:5000"
			dir := filepath.Join(root, containerdRoot, host)
			hosts := filepath.Join(dir, "hosts.toml")
			var ca []byte
			if tc.withCA {
				ca = testCA(t, "registry")
			}
			current := spec(t, helmImageRegistry(host, tc.scheme, tc.skip, ca, "app"))
			desired := spec(t, helmImageRegistry(host, "https", false, nil, "app"))
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			original, err := os.ReadFile(hosts)
			require.NoError(t, err)

			// Default transport needs no new runtime detection just to withdraw recorded overrides.
			mgr = registryconfig.NewManager(factory, dataDir)
			require.NoError(t, mgr.BeforeUpdate(ctx, current, desired))
			require.NoDirExists(t, dir)
			require.NoError(t, mgr.BeforeUpdate(ctx, current, desired))
			require.NoDirExists(t, dir)

			mgr = registryconfig.NewManager(factory, dataDir, containerdRuntime(t))
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			assertSystemFile(t, hosts, original)
			if tc.withCA {
				assertSystemFile(t, filepath.Join(dir, "ca.crt"), ca)
			}
			require.NoError(t, mgr.BeforeUpdate(ctx, current, desired))
			adopted, err := mgr.Sync(ctx, desired)
			require.NoError(t, err)
			require.Empty(t, adopted)
			require.NoDirExists(t, dir)
		})
	}
}

func TestContainerdRegistryResumesInterruptedOutput(t *testing.T) {
	_, root := trustFixture(t)
	factory := fileio.NewReadWriterFactory(root)
	runtime := containerdRuntime(t)
	const host = "registry.example.com:5000"
	const dir = containerdRoot + "/" + host
	fullDir := filepath.Join(root, dir)
	require.NoError(t, os.MkdirAll(fullDir, 0o755))
	operatorFile := filepath.Join(fullDir, "operator.crt")
	require.NoError(t, os.WriteFile(operatorFile, []byte("operator"), 0o600))
	interrupted := errors.New("interrupted registry preparation")
	mgr := registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
		rw, err := factory(user)
		return publicationReadWriter{ReadWriter: rw, replace: func(parent, name string, write func() error) error {
			if parent == dir && name == "hosts.toml" {
				return interrupted
			}
			return write()
		}}, err
	}, dataDir, runtime)
	ctx := t.Context()
	ca := testCA(t, "registry")
	empty := &v1beta1.DeviceSpec{}
	desired := spec(t, helmImageRegistry(host, "https", false, ca, "app"))
	require.ErrorIs(t, mgr.BeforeUpdate(ctx, empty, desired), interrupted)
	cert, hosts := filepath.Join(fullDir, "ca.crt"), filepath.Join(fullDir, "hosts.toml")
	certBefore := statFile(t, cert)
	require.NoFileExists(t, hosts)
	mgr = registryconfig.NewManager(factory, dataDir, runtime)
	require.NoError(t, mgr.BeforeUpdate(ctx, empty, desired))
	require.FileExists(t, hosts)
	require.True(t, os.SameFile(certBefore, statFile(t, cert)))
	require.NoError(t, syncError(mgr.Sync(ctx, empty)))
	require.NoFileExists(t, hosts)
	require.NoFileExists(t, cert)
	data, err := os.ReadFile(operatorFile)
	require.NoError(t, err)
	require.Equal(t, "operator", string(data))
	require.DirExists(t, fullDir)
}

func TestContainerdRegistryRefusesSymlinkedEndpointDirectory(t *testing.T) {
	_, root := trustFixture(t)
	mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, containerdRuntime(t))
	const host = "registry.example.com:5000"
	managedRoot := filepath.Join(root, containerdRoot)
	operatorDir := filepath.Join(root, "/etc/containerd/certs.d", host)
	require.NoError(t, os.MkdirAll(managedRoot, 0o755))
	require.NoError(t, os.MkdirAll(operatorDir, 0o755))
	require.NoError(t, os.Symlink(operatorDir, filepath.Join(managedRoot, host)))

	desired := spec(t, helmImageRegistry(host, "https", false, testCA(t, "registry"), "app"))
	require.Error(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	files, err := os.ReadDir(operatorDir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestContainerdRegistryRejectsInvalidOutputRecord(t *testing.T) {
	for _, tc := range []struct{ name, kind, path string }{
		{name: "When a hosts record points to the operator root it should be rejected", kind: "containerd-hosts", path: "/etc/containerd/certs.d/a/hosts.toml"},
		{name: "When a CA record points to a nested directory it should be rejected", kind: "containerd-ca", path: containerdRoot + "/a/b/ca.crt"},
		{name: "When a CA record names the hosts file it should be rejected", kind: "containerd-ca", path: containerdRoot + "/a/hosts.toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root := trustFixture(t)
			mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, containerdRuntime(t))
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			recordDir := filepath.Join(root, dataDir, "registry-config")
			require.NoError(t, os.MkdirAll(recordDir, 0o700))
			record := fmt.Sprintf(`{"version":1,"outputs":[{"kind":%q,"path":%q,"installed":"synthetic-marker"}]}`, tc.kind, tc.path)
			require.NoError(t, os.WriteFile(filepath.Join(recordDir, "outputs.json"), []byte(record), 0o600))
			require.ErrorContains(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})), "invalid destination")
			require.FileExists(t, path)
		})
	}
}

func containerdRuntime(t *testing.T) registryconfig.Option {
	t.Helper()
	return registryconfig.WithCRIRuntime(func(context.Context, *v1beta1.DeviceSpec) (*client.CRIRuntimeInfo, error) {
		return &client.CRIRuntimeInfo{Name: client.CRIRuntimeContainerd}, nil
	}, systemd.NewMockManager(gomock.NewController(t)), log.NewPrefixLogger("test"))
}

func helmImageRegistry(host, scheme string, skip bool, ca []byte, scopes ...string) string {
	access := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		access = append(access, fmt.Sprintf(`{"scope":%q,"consumers":[{"type":"helm-image"}]}`, scope))
	}
	trust := ""
	if ca != nil {
		trust = fmt.Sprintf(`,"ca.crt":%q`, base64.StdEncoding.EncodeToString(ca))
	}
	return fmt.Sprintf(`{"name":"registry:%[1]s","type":"registry","registry":"%[1]s","scheme":%[2]q,"skipServerVerification":%[3]t,"access":[%[4]s]%[5]s}`, host, scheme, skip, strings.Join(access, ","), trust)
}
