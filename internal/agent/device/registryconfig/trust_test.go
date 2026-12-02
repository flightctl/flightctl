package registryconfig_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containers/image/v5/pkg/sysregistriesv2"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// endpoint describes one rendered registry resource with a single
// registry-wide container access entry.
type endpoint struct {
	registry string
	scheme   v1beta1.RegistryConfigResourceScheme
	skip     bool
	ca       []byte
	password string
	user     *v1beta1.Username
	// sharedWith adds a second container consumer for another account.
	sharedWith *v1beta1.Username
}

func registrySpec(t *testing.T, endpoints ...endpoint) *v1beta1.DeviceSpec {
	t.Helper()
	resources := make([]v1beta1.ConfigResource, 0, len(endpoints))
	for _, e := range endpoints {
		scheme := e.scheme
		if scheme == "" {
			scheme = v1beta1.RegistrySchemeHTTPS
		}
		access := v1beta1.RegistryConfigAccess{Scope: lo.ToPtr(""), Consumers: []v1beta1.RegistryConfigConsumer{{Type: v1beta1.Container, User: e.user}}}
		if e.sharedWith != nil {
			access.Consumers = append(access.Consumers, v1beta1.RegistryConfigConsumer{Type: v1beta1.Container, User: e.sharedWith})
		}
		if e.password != "" {
			var auth v1beta1.OciAuth
			require.NoError(t, auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: "test", Password: e.password}))
			access.Authentication = &auth
		}
		reg := v1beta1.RegistryConfigResource{
			Type: v1beta1.Registry, Name: "registry:" + e.registry, Registry: e.registry,
			Scheme: scheme, SkipServerVerification: lo.ToPtr(e.skip), Access: []v1beta1.RegistryConfigAccess{access},
		}
		if e.ca != nil {
			reg.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(e.ca))
		}
		var resource v1beta1.ConfigResource
		require.NoError(t, resource.FromRegistryConfigResource(reg))
		resources = append(resources, resource)
	}
	return &v1beta1.DeviceSpec{ConfigResources: &resources}
}

func withAuthored(t *testing.T, desired *v1beta1.DeviceSpec, files ...v1beta1.FileSpec) *v1beta1.DeviceSpec {
	t.Helper()
	var err error
	desired.Config, err = config.FilesToProviderSpec(files)
	require.NoError(t, err)
	return desired
}

func testCA(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func trustFixture(t *testing.T) (registryconfig.Manager, string) {
	t.Helper()
	mgr, root := fixture(t)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "/etc/containers"), 0o755))
	return mgr, root
}

func caPath(registry string) string {
	return filepath.Join(consts.ContainersCertsDir, registry, "ca.crt")
}

func assertSystemFile(t *testing.T, path string, want []byte) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	require.Equal(t, fs.FileMode(0o644), info.Mode().Perm())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, got)
	dir, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o755), dir.Mode().Perm())
}

func TestRegistryTrustWritesEndpointCertificates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint endpoint
		wantAuth bool
	}{
		{name: "When an endpoint with credentials has a CA it should write the CA under the host directory", endpoint: endpoint{registry: "registry.example.com", password: "synthetic"}, wantAuth: true},
		{name: "When an endpoint has an explicit port it should keep the port in the host directory", endpoint: endpoint{registry: "registry.example.com:5000", password: "synthetic"}, wantAuth: true},
		{name: "When an anonymous endpoint has only a CA it should write the CA without credentials", endpoint: endpoint{registry: "anonymous.example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			ca := testCA(t, tc.endpoint.registry)
			tc.endpoint.ca = ca
			mainConf := filepath.Join(root, consts.ContainersRegistriesConfPath)
			require.NoError(t, os.WriteFile(mainConf, []byte("# operator\n"), 0o600))

			paths, err := mgr.Sync(t.Context(), registrySpec(t, tc.endpoint))
			require.NoError(t, err)

			assertSystemFile(t, filepath.Join(root, caPath(tc.endpoint.registry)), ca)
			require.Contains(t, paths, caPath(tc.endpoint.registry))
			if tc.wantAuth {
				assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{tc.endpoint.registry: "test:synthetic"})
			} else {
				require.Equal(t, []string{caPath(tc.endpoint.registry)}, paths)
				require.NoFileExists(t, filepath.Join(root, live(processHome)))
			}
			main, err := os.ReadFile(mainConf)
			require.NoError(t, err)
			require.Equal(t, "# operator\n", string(main))
		})
	}
}

func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

func TestRegistryTrustInstallsCertificatesBeforePreparationPulls(t *testing.T) {
	mgr, root := trustFixture(t)
	obsolete, ca := testCA(t, "obsolete"), testCA(t, "registry")
	committed := registrySpec(t,
		endpoint{registry: "plain.example.com", password: "synthetic"},
		endpoint{registry: "http.example.com", scheme: v1beta1.RegistrySchemeHTTP},
		endpoint{registry: "obsolete.example.com", ca: obsolete},
	)
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	aggregate, err := os.ReadFile(filepath.Join(root, aggregatePath))
	require.NoError(t, err)
	operatorDir := filepath.Join(root, consts.ContainersCertsDir, "registry.example.com:5000")
	require.NoError(t, os.MkdirAll(operatorDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(operatorDir, "client.cert"), []byte("operator"), 0o600))
	desired := registrySpec(t,
		endpoint{registry: "registry.example.com:5000", ca: ca},
		endpoint{registry: "plain.example.com", password: "rotated"},
		endpoint{registry: "http.example.com", scheme: v1beta1.RegistrySchemeHTTP},
		endpoint{registry: "new.example.com", skip: true},
	)

	require.NoError(t, mgr.BeforeUpdate(t.Context(), committed, desired))
	path := filepath.Join(root, caPath("registry.example.com:5000"))
	assertSystemFile(t, path, ca)
	require.Equal(t, map[string]string{"registry.example.com:5000": operatorDir}, mgr.StagedTransport().CertDirs)
	provisional := statFile(t, path)
	_, staged := mgr.StagedPath(caPath("registry.example.com:5000"))
	require.False(t, staged)
	operator, err := os.ReadFile(filepath.Join(operatorDir, "client.cert"))
	require.NoError(t, err)
	require.Equal(t, "operator", string(operator))
	assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"plain.example.com": "test:synthetic"})
	liveAggregate, err := os.ReadFile(filepath.Join(root, aggregatePath))
	require.NoError(t, err)
	require.Equal(t, aggregate, liveAggregate)
	assertSystemFile(t, filepath.Join(root, caPath("obsolete.example.com")), obsolete)

	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(t, err)
	require.Contains(t, paths, caPath("registry.example.com:5000"))
	require.True(t, os.SameFile(provisional, statFile(t, path)))
	require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
	require.Empty(t, mgr.StagedTransport().CertDirs)
	assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"plain.example.com": "test:rotated"})
	require.True(t, nativeInsecure(t, root, "http.example.com"))
	require.True(t, nativeInsecure(t, root, "new.example.com"))
	require.NoDirExists(t, filepath.Join(root, consts.ContainersCertsDir, "obsolete.example.com"))
	require.FileExists(t, filepath.Join(operatorDir, "client.cert"))
}

func TestRegistryTrustRollbackReconcilesProvisionalCertificates(t *testing.T) {
	const registry = "registry.example.com"
	for _, tc := range []struct {
		name        string
		committedCA bool
		operator    bool
		restart     bool
	}{
		{name: "When the committed spec lacks the endpoint it should remove the provisional CA and its created directory"},
		{name: "When the committed spec has another CA it should restore the committed bytes", committedCA: true},
		{name: "When the host directory holds operator files it should remove only the provisional CA", operator: true},
		{name: "When the agent restarts during preparation it should reinstall idempotently and still roll back", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			committedBytes, rotated := testCA(t, "committed"), testCA(t, "rotated")
			committed := registrySpec(t, endpoint{registry: "other.example.com", password: "synthetic"})
			if tc.committedCA {
				committed = registrySpec(t, endpoint{registry: registry, ca: committedBytes})
			}
			require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
			hostDir := filepath.Join(root, consts.ContainersCertsDir, registry)
			if tc.operator {
				require.NoError(t, os.MkdirAll(hostDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(hostDir, "client.cert"), []byte("operator"), 0o600))
			}
			desired := registrySpec(t, endpoint{registry: registry, ca: rotated})
			path := filepath.Join(root, caPath(registry))

			require.NoError(t, mgr.BeforeUpdate(t.Context(), committed, desired))
			assertSystemFile(t, path, rotated)
			if tc.restart {
				installed := statFile(t, path)
				restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
				require.NoError(t, restarted.BeforeUpdate(t.Context(), committed, desired))
				require.True(t, os.SameFile(installed, statFile(t, path)))
				mgr = restarted
			}

			require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
			switch {
			case tc.committedCA:
				assertSystemFile(t, path, committedBytes)
			case tc.operator:
				require.NoFileExists(t, path)
				require.FileExists(t, filepath.Join(hostDir, "client.cert"))
			default:
				require.NoDirExists(t, hostDir)
			}
		})
	}
}

func TestRegistryTrustAuthoredCertificateWins(t *testing.T) {
	mgr, root := trustFixture(t)
	ca := testCA(t, "generated")
	path := caPath("registry.example.com")
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: ca}))))

	const authored = "operator certificate\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(authored), 0o600))
	desired := withAuthored(t, registrySpec(t, endpoint{registry: "registry.example.com", ca: ca}), v1beta1.FileSpec{Path: path, Content: authored})
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	_, ok := mgr.StagedPath(path)
	require.False(t, ok)
	require.Empty(t, mgr.StagedTransport().CertDirs)
	got, err := os.ReadFile(filepath.Join(root, path))
	require.NoError(t, err)
	require.Equal(t, authored, string(got))

	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(t, err)
	require.NotContains(t, paths, path)
	got, err = os.ReadFile(filepath.Join(root, path))
	require.NoError(t, err)
	require.Equal(t, authored, string(got))
}

func TestRegistryTrustRemovesCertificatesWithTheirLastNeed(t *testing.T) {
	mgr, root := trustFixture(t)
	kept, dropped, shared := testCA(t, "kept"), testCA(t, "dropped"), testCA(t, "shared")
	operatorDir := filepath.Join(root, consts.ContainersCertsDir, "shared.example.com")
	require.NoError(t, os.MkdirAll(operatorDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(operatorDir, "client.cert"), []byte("operator"), 0o600))
	all := registrySpec(t,
		endpoint{registry: "kept.example.com", ca: kept},
		endpoint{registry: "dropped.example.com:5000", ca: dropped},
		endpoint{registry: "shared.example.com", ca: shared},
	)
	require.NoError(t, syncError(mgr.Sync(t.Context(), all)))
	for registry, ca := range map[string][]byte{"kept.example.com": kept, "dropped.example.com:5000": dropped, "shared.example.com": shared} {
		assertSystemFile(t, filepath.Join(root, caPath(registry)), ca)
	}

	paths, err := mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "kept.example.com", ca: kept}, endpoint{registry: "shared.example.com", password: "synthetic"}))
	require.NoError(t, err)
	require.NotContains(t, paths, caPath("dropped.example.com:5000"))
	assertSystemFile(t, filepath.Join(root, caPath("kept.example.com")), kept)
	require.NoDirExists(t, filepath.Join(root, consts.ContainersCertsDir, "dropped.example.com:5000"))
	require.NoFileExists(t, filepath.Join(root, caPath("shared.example.com")))
	require.FileExists(t, filepath.Join(operatorDir, "client.cert"))

	require.NoError(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})))
	require.NoDirExists(t, filepath.Join(root, consts.ContainersCertsDir, "kept.example.com"))
	require.DirExists(t, filepath.Join(root, consts.ContainersCertsDir))
	require.FileExists(t, filepath.Join(operatorDir, "client.cert"))
}

func TestRegistryTrustKeepsCertificateDirectoryThatGainedFiles(t *testing.T) {
	mgr, root := trustFixture(t)
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: testCA(t, "ca")}))))
	dir := filepath.Join(root, consts.ContainersCertsDir, "registry.example.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "client.key"), []byte("operator"), 0o600))

	require.NoError(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})))
	require.NoFileExists(t, filepath.Join(dir, "ca.crt"))
	require.FileExists(t, filepath.Join(dir, "client.key"))
}

func TestRegistryTrustRequiresContainersConfigDirectory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(registryconfig.Manager, *v1beta1.DeviceSpec) error
	}{
		{name: "When preparing a CA without /etc/containers it should fail", apply: func(mgr registryconfig.Manager, desired *v1beta1.DeviceSpec) error {
			return mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired)
		}},
		{name: "When committing a CA without /etc/containers it should fail", apply: func(mgr registryconfig.Manager, desired *v1beta1.DeviceSpec) error {
			return syncError(mgr.Sync(t.Context(), desired))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			require.Error(t, tc.apply(mgr, registrySpec(t, endpoint{registry: "registry.example.com", ca: testCA(t, "ca")})))
			require.NoDirExists(t, filepath.Join(root, "/etc/containers"))
		})
	}
}

func TestRegistryTrustRefusesUnsafeCertificateReplacement(t *testing.T) {
	mgr, root := trustFixture(t)
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: testCA(t, "ca")}))))
	path := filepath.Join(root, caPath("registry.example.com"))
	target := filepath.Join(root, "unrelated")
	require.NoError(t, os.WriteFile(target, []byte("unrelated"), 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(target, path))

	require.ErrorIs(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})), deviceerrors.ErrUnsafeFileType)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, fs.ModeSymlink, info.Mode().Type())
}

func TestRegistryTrustRejectsInvalidCertificateRecord(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{name: "When a certificate record nests below the host directory it should be rejected", path: "/etc/containers/certs.d/a/b/ca.crt"},
		{name: "When a certificate record escapes the certificate root it should be rejected", path: "/etc/containers/certs.d/../ca.crt"},
		{name: "When a certificate record names another file it should be rejected", path: "/etc/containers/certs.d/a/client.key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			ca := testCA(t, "ca")
			require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: ca}))))
			record := `{"version":1,"outputs":[{"kind":"ca","path":"` + tc.path + `","uid":0,"gid":0,"installed":"synthetic-marker"}]}`
			require.NoError(t, os.WriteFile(filepath.Join(root, dataDir, "registry-config/outputs.json"), []byte(record), 0o600))
			require.ErrorContains(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, registrySpec(t, endpoint{registry: "new.example.com", ca: ca})), "invalid destination")
			require.NoDirExists(t, filepath.Join(root, consts.ContainersCertsDir, "new.example.com"))
			require.ErrorContains(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})), "invalid destination")
			assertSystemFile(t, filepath.Join(root, caPath("registry.example.com")), ca)
		})
	}
}

var aggregatePath = filepath.Join(consts.ContainersRegistriesConfDir, "90-flightctl.conf")

// nativeInsecure reports the insecure setting containers/image resolves for
// registry from the configuration beneath root.
func nativeInsecure(t *testing.T, root, registry string) bool {
	t.Helper()
	sysregistriesv2.InvalidateCache()
	mainConf := filepath.Join(root, consts.ContainersRegistriesConfPath)
	if _, err := os.Stat(mainConf); os.IsNotExist(err) {
		mainConf = filepath.Join(t.TempDir(), "empty.conf")
		require.NoError(t, os.WriteFile(mainConf, nil, 0o600))
	}
	sys := &types.SystemContext{
		SystemRegistriesConfPath:    mainConf,
		SystemRegistriesConfDirPath: filepath.Join(root, consts.ContainersRegistriesConfDir),
	}
	reg, err := sysregistriesv2.FindRegistry(sys, registry+"/team/app")
	require.NoError(t, err)
	return reg != nil && reg.Insecure
}

func TestRegistryPolicyMapsTransportToInsecureMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint endpoint
		insecure bool
	}{
		{name: "When HTTPS skips verification it should use insecure mode", endpoint: endpoint{skip: true}, insecure: true},
		{name: "When HTTPS verifies certificates it should keep verified HTTPS"},
		{name: "When a verified endpoint delivers a CA it should not enable insecure mode", endpoint: endpoint{ca: testCA(t, "ca")}},
		{name: "When a verified endpoint delivers a credential it should not enable insecure mode", endpoint: endpoint{password: "synthetic"}},
		{name: "When the endpoint uses HTTP it should use insecure mode", endpoint: endpoint{scheme: v1beta1.RegistrySchemeHTTP}, insecure: true},
		{name: "When HTTP also skips verification it should use insecure mode", endpoint: endpoint{scheme: v1beta1.RegistrySchemeHTTP, skip: true}, insecure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			tc.endpoint.registry = "registry.example.com:5000"
			desired := registrySpec(t, tc.endpoint)

			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			require.Equal(t, tc.insecure, mgr.StagedTransport().Insecure["registry.example.com:5000"])
			require.NoFileExists(t, filepath.Join(root, aggregatePath))

			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			require.Equal(t, tc.insecure, nativeInsecure(t, root, "registry.example.com:5000"))
			if tc.insecure {
				require.Contains(t, paths, aggregatePath)
				info, err := os.Stat(filepath.Join(root, aggregatePath))
				require.NoError(t, err)
				require.Equal(t, fs.FileMode(0o644), info.Mode().Perm())
			} else {
				require.NotContains(t, paths, aggregatePath)
				require.NoFileExists(t, filepath.Join(root, aggregatePath))
			}
			require.NoFileExists(t, filepath.Join(root, consts.ContainersRegistriesConfPath))
			require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
			require.Empty(t, mgr.StagedTransport().Insecure)
		})
	}
}

func TestRegistryPolicyAggregateIsDeterministic(t *testing.T) {
	a := endpoint{registry: "a.example.com", skip: true, password: "synthetic"}
	b := endpoint{registry: "b.example.com:5000", scheme: v1beta1.RegistrySchemeHTTP}
	c := endpoint{registry: "c.example.com", ca: testCA(t, "c")}
	var want []byte
	for _, order := range [][]endpoint{{a, b, c}, {c, b, a}, {b, c, a}} {
		mgr, root := trustFixture(t)
		mainConf := filepath.Join(root, consts.ContainersRegistriesConfPath)
		require.NoError(t, os.WriteFile(mainConf, []byte("unqualified-search-registries = []\n"), 0o600))
		require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, order...))))
		got, err := os.ReadFile(filepath.Join(root, aggregatePath))
		require.NoError(t, err)
		if want == nil {
			want = got
		}
		require.Equal(t, string(want), string(got))
		require.True(t, nativeInsecure(t, root, "a.example.com"))
		require.True(t, nativeInsecure(t, root, "b.example.com:5000"))
		require.False(t, nativeInsecure(t, root, "c.example.com"))
		main, err := os.ReadFile(mainConf)
		require.NoError(t, err)
		require.Equal(t, "unqualified-search-registries = []\n", string(main))
	}
}

func TestRegistryPolicyRemovesEntriesWithTheirLastNeed(t *testing.T) {
	mgr, root := trustFixture(t)
	a := endpoint{registry: "a.example.com", skip: true}
	b := endpoint{registry: "b.example.com", scheme: v1beta1.RegistrySchemeHTTP}
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, a, b))))
	require.True(t, nativeInsecure(t, root, "a.example.com"))
	require.True(t, nativeInsecure(t, root, "b.example.com"))

	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, b, endpoint{registry: "a.example.com"}))))
	require.False(t, nativeInsecure(t, root, "a.example.com"))
	require.True(t, nativeInsecure(t, root, "b.example.com"))

	paths, err := mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "b.example.com", ca: testCA(t, "b")}))
	require.NoError(t, err)
	require.NotContains(t, paths, aggregatePath)
	require.NoFileExists(t, filepath.Join(root, aggregatePath))
	require.DirExists(t, filepath.Join(root, consts.ContainersRegistriesConfDir))
	require.FileExists(t, filepath.Join(root, caPath("b.example.com")))
}

func TestRegistryConfigurationSharedAcrossConsumersFollowsLastNeed(t *testing.T) {
	mgr, root := trustFixture(t)
	ca := testCA(t, "shared")
	operatorDir := filepath.Join(root, consts.ContainersCertsDir, "operator.example.com")
	require.NoError(t, os.MkdirAll(operatorDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(operatorDir, "ca.crt"), []byte("operator"), 0o600))
	shared := endpoint{registry: "shared.example.com", skip: true, ca: ca}
	other := endpoint{registry: "other.example.com:5000", scheme: v1beta1.RegistrySchemeHTTP}
	both := shared
	both.sharedWith = lo.ToPtr(v1beta1.Username("workload"))
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, both, other))))
	sharedCA := filepath.Join(root, caPath("shared.example.com"))
	installed := statFile(t, sharedCA)
	aggregate, err := os.ReadFile(filepath.Join(root, aggregatePath))
	require.NoError(t, err)

	// Removing one of the endpoint's consumers keeps its CA and policy.
	committed := registrySpec(t, shared, other)
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	require.True(t, os.SameFile(installed, statFile(t, sharedCA)))
	require.True(t, nativeInsecure(t, root, "shared.example.com"))
	require.True(t, nativeInsecure(t, root, "other.example.com:5000"))

	// Rolling back a provisional attempt removes only its additions.
	attempt := registrySpec(t, shared, other, endpoint{registry: "new.example.com", ca: testCA(t, "new")})
	require.NoError(t, mgr.BeforeUpdate(t.Context(), committed, attempt))
	require.FileExists(t, filepath.Join(root, caPath("new.example.com")))
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	require.NoError(t, mgr.AfterUpdate(t.Context(), attempt))
	require.NoDirExists(t, filepath.Join(root, consts.ContainersCertsDir, "new.example.com"))
	require.True(t, os.SameFile(installed, statFile(t, sharedCA)))
	liveAggregate, err := os.ReadFile(filepath.Join(root, aggregatePath))
	require.NoError(t, err)
	require.Equal(t, aggregate, liveAggregate)

	// Removing the endpoint's last consumer withdraws only its CA and entry.
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, other))))
	require.NoDirExists(t, filepath.Dir(sharedCA))
	require.False(t, nativeInsecure(t, root, "shared.example.com"))
	require.True(t, nativeInsecure(t, root, "other.example.com:5000"))

	require.NoError(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})))
	require.NoFileExists(t, filepath.Join(root, aggregatePath))
	operator, err := os.ReadFile(filepath.Join(operatorDir, "ca.crt"))
	require.NoError(t, err)
	require.Equal(t, "operator", string(operator))
}

func TestRegistryPolicyTightensBeforePreparationPulls(t *testing.T) {
	const a, b, c = "a.example.com", "b.example.com:5000", "c.example.com"
	committed := func(t *testing.T) *v1beta1.DeviceSpec {
		return registrySpec(t, endpoint{registry: a, skip: true}, endpoint{registry: b, scheme: v1beta1.RegistrySchemeHTTP})
	}
	for _, tc := range []struct {
		name      string
		desired   func(t *testing.T) *v1beta1.DeviceSpec
		edit      func(t *testing.T, path string)
		restart   bool
		before    map[string]bool
		withdrawn bool
	}{
		{
			name: "When an endpoint becomes verified it should drop its entry before pulls without adding new endpoints",
			desired: func(t *testing.T) *v1beta1.DeviceSpec {
				return registrySpec(t, endpoint{registry: a}, endpoint{registry: b, scheme: v1beta1.RegistrySchemeHTTP}, endpoint{registry: c, skip: true})
			},
			before: map[string]bool{a: false, b: true, c: false},
		},
		{
			name: "When an insecure endpoint is no longer needed it should drop its entry before pulls",
			desired: func(t *testing.T) *v1beta1.DeviceSpec {
				return registrySpec(t, endpoint{registry: b, scheme: v1beta1.RegistrySchemeHTTP})
			},
			before: map[string]bool{a: false, b: true},
		},
		{
			name: "When the agent restarts during preparation it should keep the tightened policy without rewriting",
			desired: func(t *testing.T) *v1beta1.DeviceSpec {
				return registrySpec(t, endpoint{registry: a}, endpoint{registry: b, scheme: v1beta1.RegistrySchemeHTTP})
			},
			restart: true,
			before:  map[string]bool{a: false, b: true},
		},
		{
			name: "When no committed endpoint stays insecure it should withdraw the policy before pulls",
			desired: func(t *testing.T) *v1beta1.DeviceSpec {
				return registrySpec(t, endpoint{registry: a}, endpoint{registry: c, skip: true})
			},
			before:    map[string]bool{a: false, b: false, c: false},
			withdrawn: true,
		},
		{
			name:    "When the live policy is not recognizable it should withdraw it before pulls",
			desired: committed,
			edit: func(t *testing.T, path string) {
				require.NoError(t, os.WriteFile(path, []byte("[[registry]]\nlocation = \"a.example.com\"\ninsecure = true\n"), 0o600))
			},
			before:    map[string]bool{a: false, b: false},
			withdrawn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			require.NoError(t, syncError(mgr.Sync(t.Context(), committed(t))))
			path := filepath.Join(root, aggregatePath)
			committedBytes, err := os.ReadFile(path)
			require.NoError(t, err)
			if tc.edit != nil {
				tc.edit(t, path)
			}
			desired := tc.desired(t)

			require.NoError(t, mgr.BeforeUpdate(t.Context(), committed(t), desired))
			if tc.withdrawn {
				require.NoFileExists(t, path)
			}
			if tc.restart {
				tightened := statFile(t, path)
				restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
				require.NoError(t, restarted.BeforeUpdate(t.Context(), committed(t), desired))
				require.True(t, os.SameFile(tightened, statFile(t, path)))
				mgr = restarted
			}
			for registry, want := range tc.before {
				require.Equal(t, want, nativeInsecure(t, root, registry), registry)
			}

			// Rolling back reconciles the committed spec and restores its policy.
			require.NoError(t, syncError(mgr.Sync(t.Context(), committed(t))))
			restored, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, committedBytes, restored)
		})
	}
}

func TestRegistryPolicyRejectsInvalidRecord(t *testing.T) {
	mgr, root := trustFixture(t)
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "a.example.com", skip: true}))))
	record := `{"version":1,"outputs":[{"kind":"policy","path":"/etc/containers/registries.conf","uid":0,"gid":0,"installed":"synthetic-marker"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(root, dataDir, "registry-config/outputs.json"), []byte(record), 0o600))
	require.ErrorContains(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})), "invalid destination")
	require.True(t, nativeInsecure(t, root, "a.example.com"))
}

// policyEndpoints returns an insecure endpoint with auth and CA, and an
// unrelated insecure endpoint.
func policyEndpoints(t *testing.T) (*v1beta1.DeviceSpec, []byte) {
	t.Helper()
	ca := testCA(t, "a")
	return registrySpec(t,
		endpoint{registry: "a.example.com", skip: true, ca: ca, password: "synthetic"},
		endpoint{registry: "b.example.com:5000", scheme: v1beta1.RegistrySchemeHTTP},
	), ca
}

func TestRegistryPolicySuppressedByAuthoredPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authored   []v1beta1.FileSpec
		diskOnly   string
		suppressed bool
	}{
		{name: "When the main registries.conf is authored it should suppress the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfPath, Content: "[[registry]]\nlocation = \"a.example.com\"\n"}}, suppressed: true},
		{name: "When a drop-in sorting before the aggregate is authored it should suppress the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfDir + "/10-local.conf", Content: "[[registry]]\nlocation = \"a.example.com\"\n"}}, suppressed: true},
		{name: "When a drop-in sorting after the aggregate is authored it should suppress the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfDir + "/99-local.conf", Content: "[[registry]]\nprefix = \"a.example.com/team\"\nlocation = \"a.example.com/team\"\n"}}, suppressed: true},
		{name: "When an empty drop-in is authored it should still suppress the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfDir + "/10-empty.conf"}}, suppressed: true},
		{name: "When a policy file exists only on disk it should keep the aggregate", diskOnly: consts.ContainersRegistriesConfDir + "/10-local.conf"},
		{name: "When a non-conf file is authored in the drop-in directory it should keep the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfDir + "/notes.txt", Content: "notes"}}},
		{name: "When a conf file is authored in a nested directory it should keep the aggregate", authored: []v1beta1.FileSpec{{Path: consts.ContainersRegistriesConfDir + "/nested/10-local.conf", Content: "notes"}}},
		{name: "When a conf file is authored beside the drop-in directory it should keep the aggregate", authored: []v1beta1.FileSpec{{Path: "/etc/containers/10-local.conf", Content: "notes"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			desired, ca := policyEndpoints(t)
			if tc.diskOnly != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(root, consts.ContainersRegistriesConfDir), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, tc.diskOnly), []byte("# operator\n"), 0o600))
			}
			if tc.authored != nil {
				desired = withAuthored(t, desired, tc.authored...)
			}

			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			transport := mgr.StagedTransport()
			assertSystemFile(t, filepath.Join(root, caPath("a.example.com")), ca)
			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)

			assertSystemFile(t, filepath.Join(root, caPath("a.example.com")), ca)
			assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"a.example.com": "test:synthetic"})
			if tc.suppressed {
				require.Empty(t, transport.Insecure)
				require.NotContains(t, paths, consts.ContainersPolicyAggregatePath)
				require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))
				return
			}
			require.Equal(t, map[string]bool{"a.example.com": true, "b.example.com:5000": true}, transport.Insecure)
			require.Contains(t, paths, consts.ContainersPolicyAggregatePath)
			require.True(t, nativeInsecure(t, root, "a.example.com"))
			require.True(t, nativeInsecure(t, root, "b.example.com:5000"))
		})
	}
}

func TestRegistryPolicyWithdrawsAggregateBeforePulls(t *testing.T) {
	mgr, root := trustFixture(t)
	committed, _ := policyEndpoints(t)
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	require.FileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))

	desired, _ := policyEndpoints(t)
	desired = withAuthored(t, desired, v1beta1.FileSpec{Path: consts.ContainersRegistriesConfDir + "/10-local.conf"})
	require.NoError(t, mgr.BeforeUpdate(t.Context(), committed, desired))
	require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))
	require.Empty(t, mgr.StagedTransport().Insecure)

	// Rolling back reconciles the committed spec, which restores the aggregate.
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	require.True(t, nativeInsecure(t, root, "a.example.com"))
	require.True(t, nativeInsecure(t, root, "b.example.com:5000"))
}

func TestRegistryPolicyWithdrawalRefusesUnsafeReplacement(t *testing.T) {
	mgr, root := trustFixture(t)
	committed, _ := policyEndpoints(t)
	require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
	path := filepath.Join(root, consts.ContainersPolicyAggregatePath)
	target := filepath.Join(root, "unrelated")
	require.NoError(t, os.WriteFile(target, []byte("unrelated"), 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(target, path))

	desired, _ := policyEndpoints(t)
	desired = withAuthored(t, desired, v1beta1.FileSpec{Path: consts.ContainersRegistriesConfDir + "/10-local.conf"})
	require.ErrorIs(t, mgr.BeforeUpdate(t.Context(), committed, desired), deviceerrors.ErrUnsafeFileType)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, fs.ModeSymlink, info.Mode().Type())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "unrelated", string(got))
}

func TestRegistryPolicyAuthoredAggregatePath(t *testing.T) {
	const authored = "[[registry]]\nlocation = \"a.example.com\"\n"
	for _, tc := range []struct {
		name             string
		replacedOnDisk   bool
		wantLiveAuthored bool
	}{
		{name: "When the live aggregate is still generated it should withdraw it before pulls"},
		{name: "When the authored replacement is already in place it should keep it", replacedOnDisk: true, wantLiveAuthored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			committed, _ := policyEndpoints(t)
			require.NoError(t, syncError(mgr.Sync(t.Context(), committed)))
			livePath := filepath.Join(root, consts.ContainersPolicyAggregatePath)
			if tc.replacedOnDisk {
				require.NoError(t, os.Remove(livePath))
				require.NoError(t, os.WriteFile(livePath, []byte(authored), 0o600))
			}

			desired, _ := policyEndpoints(t)
			desired = withAuthored(t, desired, v1beta1.FileSpec{Path: consts.ContainersPolicyAggregatePath, Content: authored})
			require.NoError(t, mgr.BeforeUpdate(t.Context(), committed, desired))
			if tc.wantLiveAuthored {
				got, err := os.ReadFile(livePath)
				require.NoError(t, err)
				require.Equal(t, authored, string(got))
			} else {
				require.NoFileExists(t, livePath)
				// The ordinary config controller writes the authored file at commit.
				require.NoError(t, os.WriteFile(livePath, []byte(authored), 0o600))
			}

			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			require.NotContains(t, paths, consts.ContainersPolicyAggregatePath)
			got, err := os.ReadFile(livePath)
			require.NoError(t, err)
			require.Equal(t, authored, string(got))
			require.NoError(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{Config: desired.Config})))
			require.FileExists(t, livePath)
		})
	}
}

func TestRegistryPolicyResumesAfterLastAuthoredPolicy(t *testing.T) {
	mgr, root := trustFixture(t)
	first := v1beta1.FileSpec{Path: consts.ContainersRegistriesConfDir + "/10-local.conf"}
	second := v1beta1.FileSpec{Path: consts.ContainersRegistriesConfPath}
	both, _ := policyEndpoints(t)
	both = withAuthored(t, both, first, second)
	require.NoError(t, syncError(mgr.Sync(t.Context(), both)))
	require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))

	one, _ := policyEndpoints(t)
	one = withAuthored(t, one, second)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), both, one))
	require.Empty(t, mgr.StagedTransport().Insecure)
	require.NoError(t, syncError(mgr.Sync(t.Context(), one)))
	require.NoFileExists(t, filepath.Join(root, consts.ContainersPolicyAggregatePath))

	none, _ := policyEndpoints(t)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), one, none))
	require.Len(t, mgr.StagedTransport().Insecure, 2)
	paths, err := mgr.Sync(t.Context(), none)
	require.NoError(t, err)
	require.Contains(t, paths, consts.ContainersPolicyAggregatePath)
	require.True(t, nativeInsecure(t, root, "a.example.com"))
	require.True(t, nativeInsecure(t, root, "b.example.com:5000"))
}

func TestRegistryTrustIndependentOfAuthoredAuth(t *testing.T) {
	mgr, root := trustFixture(t)
	const authored = "{ \"auths\": {} }\n"
	desired, ca := policyEndpoints(t)
	desired = withAuthored(t, desired, v1beta1.FileSpec{Path: live(processHome), Content: authored})

	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	_, ok := mgr.StagedPath(live(processHome))
	require.False(t, ok)
	assertSystemFile(t, filepath.Join(root, caPath("a.example.com")), ca)
	require.True(t, mgr.StagedTransport().Insecure["a.example.com"])

	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{caPath("a.example.com"), consts.ContainersPolicyAggregatePath}, paths)
	require.NoFileExists(t, filepath.Join(root, live(processHome)))
	assertSystemFile(t, filepath.Join(root, caPath("a.example.com")), ca)
	require.True(t, nativeInsecure(t, root, "a.example.com"))
}
