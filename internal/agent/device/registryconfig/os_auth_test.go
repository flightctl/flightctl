package registryconfig_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/stretchr/testify/require"
)

const osAccess = `{"name":"registry:os.example.com:5000","type":"registry","registry":"os.example.com:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"systems/target","authentication":{"authType":"docker","username":"update","password":"target"},"consumers":[{"type":"os","user":"root"},{"type":"os","user":""}]},{"scope":"systems/deltas","authentication":{"authType":"docker","username":"update","password":"delta"},"consumers":[{"type":"os"},{"type":"container"}]},{"scope":"workloads","authentication":{"authType":"docker","username":"app","password":"app"},"consumers":[{"type":"container"}]},{"scope":"public","consumers":[{"type":"os"}]}]}`

func TestOSAuthLifecycle(t *testing.T) {
	want := map[string]string{"os.example.com:5000/systems/target": "update:target", "os.example.com:5000/systems/deltas": "update:delta"}
	for _, tc := range []struct {
		name     string
		authored bool
	}{
		{name: "When OS credentials are delivered it should privately stage and commit only OS scopes"},
		{name: "When OS auth is authored it should keep the authored file and still generate container auth", authored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := filepath.Join(root, consts.OSTreeAuthPath)
			require.NoError(t, os.Mkdir(filepath.Join(root, "etc"), 0o755))
			desired := spec(t, osAccess)
			const body = "{ \"auths\": {} }\n"
			if tc.authored {
				withAuthored(t, desired, v1beta1.FileSpec{Path: "/etc/ostree/./auth.json", Content: body})
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			}
			require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
			staged, ok := mgr.StagedPath(consts.OSTreeAuthPath)
			require.Equal(t, !tc.authored, ok)
			if !tc.authored {
				assertAuth(t, staged, want)
				require.NoFileExists(t, path)
			}
			containerPath := live(processHome)
			outputs, err := mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			assertAuth(t, filepath.Join(root, containerPath), map[string]string{"os.example.com:5000/systems/deltas": "update:delta", "os.example.com:5000/workloads": "app:app"})
			require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
			if tc.authored {
				require.Equal(t, []string{containerPath}, outputs)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, body, string(data))
				return
			}
			require.ElementsMatch(t, []string{containerPath, consts.OSTreeAuthPath}, outputs)
			assertAuth(t, path, want)
			require.NoFileExists(t, staged)
		})
	}
}

func TestOSAuthWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pendingOS  bool
		unrecorded bool
	}{
		{name: "When OS still needs a pull it should avoid reusing the committed credential until withdrawal", pendingOS: true},
		{name: "When the OS is removed it should withdraw auth only on sync"},
		{name: "When an OS auth file is unmanaged it should leave it available", pendingOS: true, unrecorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := filepath.Join(root, consts.OSTreeAuthPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			current := spec(t, osAccess)
			if tc.unrecorded {
				current = &v1beta1.DeviceSpec{}
				require.NoError(t, os.WriteFile(path, []byte(`{"auths":{}}`), 0o600))
			} else {
				require.NoError(t, syncError(mgr.Sync(t.Context(), current)))
			}
			desired := &v1beta1.DeviceSpec{}
			if tc.pendingOS {
				desired.Os = &v1beta1.DeviceOsSpec{Image: "os.example.com:5000/systems/target:v2"}
			}
			restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
			previous, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, restarted.BeforeUpdate(t.Context(), current, desired))
			staged, ok := restarted.StagedPath(consts.OSTreeAuthPath)
			require.Equal(t, tc.pendingOS && !tc.unrecorded, ok)
			if ok {
				assertAuth(t, staged, nil)
			}
			unchanged, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, previous, unchanged)
			require.NoError(t, syncError(restarted.Sync(t.Context(), desired)))
			if tc.unrecorded {
				require.FileExists(t, path)
			} else {
				require.NoFileExists(t, path)
			}
			require.NoError(t, restarted.AfterUpdate(t.Context(), desired))
			if ok {
				require.NoFileExists(t, staged)
			}
		})
	}
}

func TestOSAuthRejectsUnsafeDestination(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(string, string) error
	}{
		{name: "When OS auth is a symbolic link it should reject preparation", link: os.Symlink},
		{name: "When OS auth shares a hard link it should reject preparation", link: os.Link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := filepath.Join(root, consts.OSTreeAuthPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			sentinel := filepath.Join(root, "operator-data")
			require.NoError(t, os.WriteFile(sentinel, []byte("unchanged"), 0o600))
			require.NoError(t, tc.link(sentinel, path))
			desired := spec(t, osAccess)
			require.ErrorIs(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired), deviceerrors.ErrUnsafeFileType)
			_, staged := mgr.StagedPath(consts.OSTreeAuthPath)
			require.False(t, staged)
			data, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			require.Equal(t, "unchanged", string(data))
		})
	}
}
