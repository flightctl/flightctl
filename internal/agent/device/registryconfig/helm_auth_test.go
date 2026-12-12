package registryconfig_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/stretchr/testify/require"
)

const helmAccess = `{"name":"registry:charts.example.com:5000","type":"registry","registry":"charts.example.com:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"chart","password":"fixture"},"consumers":[{"type":"helm-chart","user":"root"}]},{"scope":"team","authentication":{"authType":"docker","username":"image","password":"fixture"},"consumers":[{"type":"container"}]}]}`

const helmAnonymous = `{"name":"registry:public.example.com","type":"registry","registry":"public.example.com","scheme":"https","skipServerVerification":false,"access":[{"scope":"","consumers":[{"type":"helm-chart"}]}]}`

func TestHelmAuthLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authored string
	}{
		{name: "When chart auth is delivered it should stage and publish only registry-wide entries"},
		{name: "When Helm auth is authored it should leave the authored Helm context intact", authored: "/root/.config/helm/./registry/config.json"},
		{name: "When root container auth is authored it should suppress generated Helm auth", authored: consts.RootContainersAuthPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := filepath.Join(root, consts.HelmRegistryConfigPath)
			require.NoError(t, os.Mkdir(filepath.Join(root, "root"), 0o700))
			want := map[string]string{"charts.example.com:5000": "chart:fixture", "second.example.com": "second:fixture"}
			second := `{"name":"registry:second.example.com","type":"registry","registry":"second.example.com","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"second","password":"fixture"},"consumers":[{"type":"helm-chart"}]}]}`
			desired := spec(t, helmAccess, second, helmAnonymous)
			const body = "{ \"auths\": {} }\n"
			if tc.authored != "" {
				withAuthored(t, desired, v1beta1.FileSpec{Path: tc.authored, Content: body})
				file := filepath.Join(root, tc.authored)
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
				require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
			}
			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			stage, ok := mgr.StagedPath(consts.HelmRegistryConfigPath)
			require.Equal(t, tc.authored == "", ok)
			if ok {
				require.NoFileExists(t, path)
				assertAuth(t, stage, want)
			}
			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"charts.example.com:5000/team": "image:fixture"})
			require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
			if tc.authored != "" {
				require.Equal(t, []string{live(processHome)}, paths)
				data, err := os.ReadFile(filepath.Join(root, tc.authored))
				require.NoError(t, err)
				require.Equal(t, body, string(data))
				return
			}
			require.ElementsMatch(t, []string{consts.HelmRegistryConfigPath, live(processHome)}, paths)
			assertAuth(t, path, want)
			require.NoFileExists(t, stage)
			withdrawn := spec(t, helmAnonymous)
			require.NoError(t, mgr.BeforeUpdate(t.Context(), desired, withdrawn))
			_, ok = mgr.StagedPath(consts.HelmRegistryConfigPath)
			require.False(t, ok)
			assertAuth(t, path, want)
			require.NoError(t, syncError(mgr.Sync(t.Context(), withdrawn)))
			require.NoFileExists(t, path)
		})
	}
}

func TestHelmChartStagesSupplementalCA(t *testing.T) {
	const registry = "charts.example.com:5000"
	for _, tc := range []struct {
		name     string
		authored bool
	}{
		{name: "When an anonymous chart endpoint has a delivered CA it should stage the endpoint CA"},
		{name: "When an exact CA path is authored it should stage the authored bytes", authored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			ca := testCA(t, "Repository CA")
			desired := spec(t, fmt.Sprintf(`{"name":"registry:%[1]s","type":"registry","registry":"%[1]s","scheme":"https","skipServerVerification":false,"ca.crt":%[2]q,"access":[{"scope":"","consumers":[{"type":"helm-chart"}]}]}`, registry, base64.StdEncoding.EncodeToString(ca)))
			if tc.authored {
				ca = testCA(t, "Operator CA")
				withAuthored(t, desired, v1beta1.FileSpec{Path: caPath(registry), Content: string(ca)})
			}
			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			transport := mgr.StagedTransport()
			require.Empty(t, transport.Insecure)
			require.Len(t, transport.HelmCharts, 1)
			profile := transport.HelmCharts[registry]
			require.NotEmpty(t, profile.AdditionalCADir)
			staged := filepath.Join(profile.AdditionalCADir, "ca.crt")
			got, err := os.ReadFile(staged)
			require.NoError(t, err)
			require.Equal(t, ca, got)
			require.NoFileExists(t, filepath.Join(root, caPath(registry)))
			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			require.Empty(t, paths)
			require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
			require.NoFileExists(t, staged)
			require.Empty(t, mgr.StagedTransport().HelmCharts)
		})
	}
}

func TestHelmOnlyRegistryDoesNotPublishContainersPolicy(t *testing.T) {
	mgr, _ := fixture(t)
	desired := spec(t, `{"name":"registry:charts.example.com","type":"registry","registry":"charts.example.com","scheme":"http","skipServerVerification":true,"access":[{"scope":"","consumers":[{"type":"helm-chart"}]}]}`)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	transport := mgr.StagedTransport()
	require.Empty(t, transport.Insecure)
	require.True(t, transport.HelmCharts["charts.example.com"].PlainHTTP)
	require.Empty(t, transport.HelmCharts["charts.example.com"].AdditionalCADir)
	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(t, err)
	require.Empty(t, paths)
}
