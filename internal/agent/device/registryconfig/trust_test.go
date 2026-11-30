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

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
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

func TestRegistryTrustStagesCertificatesForPreparation(t *testing.T) {
	mgr, root := trustFixture(t)
	ca := testCA(t, "registry")
	desired := registrySpec(t, endpoint{registry: "registry.example.com:5000", ca: ca}, endpoint{registry: "plain.example.com", password: "synthetic"})
	require.Empty(t, mgr.StagedTransport().CertDirs)

	require.NoError(t, mgr.BeforeUpdate(t.Context(), desired))
	transport := mgr.StagedTransport()
	require.Len(t, transport.CertDirs, 1)
	dir := transport.CertDirs["registry.example.com:5000"]
	require.NotEmpty(t, dir)
	assertSystemFile(t, filepath.Join(dir, "ca.crt"), ca)
	require.NoFileExists(t, filepath.Join(root, caPath("registry.example.com:5000")))

	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
	require.Empty(t, mgr.StagedTransport().CertDirs)
	require.NoDirExists(t, dir)
	assertSystemFile(t, filepath.Join(root, caPath("registry.example.com:5000")), ca)
}

func TestRegistryTrustAuthoredCertificateWins(t *testing.T) {
	mgr, root := trustFixture(t)
	ca := testCA(t, "generated")
	path := caPath("registry.example.com")
	require.NoError(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: ca}))))

	const authored = "operator certificate\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(authored), 0o600))
	desired := withAuthored(t, registrySpec(t, endpoint{registry: "registry.example.com", ca: ca}), v1beta1.FileSpec{Path: path, Content: authored})
	require.NoError(t, mgr.BeforeUpdate(t.Context(), desired))
	require.Empty(t, mgr.StagedTransport().CertDirs)
	_, ok := mgr.StagedPath(path)
	require.False(t, ok)

	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(t, err)
	require.NotContains(t, paths, path)
	got, err := os.ReadFile(filepath.Join(root, path))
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
	mgr, root := fixture(t)
	require.Error(t, syncError(mgr.Sync(t.Context(), registrySpec(t, endpoint{registry: "registry.example.com", ca: testCA(t, "ca")}))))
	require.NoDirExists(t, filepath.Join(root, "/etc/containers"))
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
			require.ErrorContains(t, syncError(mgr.Sync(t.Context(), &v1beta1.DeviceSpec{})), "invalid destination")
			assertSystemFile(t, filepath.Join(root, caPath("registry.example.com")), ca)
		})
	}
}
