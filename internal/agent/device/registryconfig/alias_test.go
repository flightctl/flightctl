package registryconfig_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/userutil"
	"github.com/stretchr/testify/require"
)

// aliasAccess delivers registry-wide auth to the agent's account and Helm
// charts, and path-scoped auth to two named accounts.
const aliasAccess = `{"name":"registry:quay.io:5000","type":"registry","registry":"quay.io:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"root","password":"fixture"},"consumers":[{"type":"container"},{"type":"helm-chart"}]},{"scope":"team","authentication":{"authType":"docker","username":"named","password":"fixture"},"consumers":[{"type":"container","user":"workload"},{"type":"container","user":"svc"}]}]}`

const workloadAccess = `{"name":"registry:quay.io:5000","type":"registry","registry":"quay.io:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"team","authentication":{"authType":"docker","username":"named","password":"fixture"},"consumers":[{"type":"container","user":"workload"}]}]}`

// imageModeFixture lays out the image-mode aliases /root -> var/roothome,
// /home -> var/home and /srv -> var/srv beneath a test root.
func imageModeFixture(t *testing.T) string {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp")
	root := t.TempDir()
	for _, dir := range []string{"var/roothome", "var/home/workload", "var/srv/svc", dataDir, "tmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	for name, target := range map[string]string{"root": "var/roothome", "home": "var/home", "srv": "var/srv"} {
		require.NoError(t, os.Symlink(target, filepath.Join(root, name)))
	}
	return root
}

func imageModeAccount(name v1beta1.Username) (userutil.Account, error) {
	homes := map[v1beta1.Username]string{"": "/root", "workload": "/home/workload", "svc": "/srv/svc"}
	home, ok := homes[name]
	if !ok {
		return userutil.Account{}, fs.ErrNotExist
	}
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid()) //nolint:gosec // effective IDs are nonnegative
	return userutil.Account{UID: uid, GID: gid, HomeDir: home}, nil
}

func TestRegistryAuthFollowsTrustedHomeAliases(t *testing.T) {
	require := require.New(t)
	root := imageModeFixture(t)
	newManager := func() registryconfig.Manager {
		return registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(imageModeAccount))
	}
	mgr := newManager()
	t.Cleanup(func() { require.NoError(mgr.Cleanup()) })
	rootAuth := map[string]string{"quay.io:5000": "root:fixture"}
	namedAuth := map[string]string{"quay.io:5000/team": "named:fixture"}
	// Each logical destination maps to its location behind the alias.
	outputs := []struct {
		logical, resolved string
		entries           map[string]string
	}{
		{logical: consts.RootContainersAuthPath, resolved: "var/roothome/.config/containers/auth.json", entries: rootAuth},
		{logical: consts.HelmRegistryConfigPath, resolved: "var/roothome/.config/helm/registry/config.json", entries: rootAuth},
		{logical: live("/home/workload"), resolved: "var/home/workload/.config/containers/auth.json", entries: namedAuth},
		{logical: live("/srv/svc"), resolved: "var/srv/svc/.config/containers/auth.json", entries: namedAuth},
	}
	desired := spec(t, aliasAccess)

	require.NoError(mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	var logical []string
	for _, out := range outputs {
		staged, ok := mgr.StagedPath(out.logical)
		require.True(ok, out.logical)
		assertAuth(t, staged, out.entries)
		require.NoFileExists(filepath.Join(root, out.resolved))
		logical = append(logical, out.logical)
	}

	paths, err := mgr.Sync(t.Context(), desired)
	require.NoError(err)
	require.ElementsMatch(logical, paths)
	for _, out := range outputs {
		assertAuth(t, filepath.Join(root, out.resolved), out.entries)
	}
	managed, err := mgr.IsManagedAuth(consts.HelmRegistryConfigPath)
	require.NoError(err)
	require.True(managed)
	record, err := os.ReadFile(filepath.Join(root, dataDir, "registry-config/outputs.json"))
	require.NoError(err)
	require.Contains(string(record), live("/home/workload"))
	require.NotContains(string(record), "/var/home")
	require.NoError(mgr.AfterUpdate(t.Context(), desired))

	restarted := newManager()
	require.NoError(syncError(restarted.Sync(t.Context(), &v1beta1.DeviceSpec{})))
	for _, out := range outputs {
		require.NoFileExists(filepath.Join(root, out.resolved))
	}
	for name, target := range map[string]string{"root": "var/roothome", "home": "var/home", "srv": "var/srv"} {
		linked, err := os.Readlink(filepath.Join(root, name))
		require.NoError(err)
		require.Equal(target, linked)
	}
}

func TestRegistryAuthKeepsFileWhenHomeMovesBetweenAliases(t *testing.T) {
	testCases := []struct {
		name    string
		prepare bool
	}{
		{name: "When an update moves the home to an alias it should keep the file through preparation and sync", prepare: true},
		{name: "When a sync without preparation moves the home to an alias it should keep the file"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := imageModeFixture(t)
			home := "/var/home/workload"
			lookup := func(name v1beta1.Username) (userutil.Account, error) {
				if name != "workload" {
					return userutil.Account{}, fs.ErrNotExist
				}
				uid, gid := uint32(os.Geteuid()), uint32(os.Getegid()) //nolint:gosec // effective IDs are nonnegative
				return userutil.Account{UID: uid, GID: gid, HomeDir: home}, nil
			}
			mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(lookup))
			t.Cleanup(func() { require.NoError(mgr.Cleanup()) })
			file := filepath.Join(root, "var/home/workload/.config/containers/auth.json")
			want := map[string]string{"quay.io:5000/team": "named:fixture"}
			current := spec(t, workloadAccess)
			require.NoError(syncError(mgr.Sync(t.Context(), current)))
			assertAuth(t, file, want)

			home = "/home/workload"
			desired := spec(t, workloadAccess)
			if tc.prepare {
				require.NoError(mgr.BeforeUpdate(t.Context(), current, desired))
				assertAuth(t, file, want)
			}
			paths, err := mgr.Sync(t.Context(), desired)
			require.NoError(err)
			require.Equal([]string{live(home)}, paths)
			require.NoError(mgr.AfterUpdate(t.Context(), desired))
			assertAuth(t, file, want)

			data, err := os.ReadFile(filepath.Join(root, dataDir, "registry-config/outputs.json"))
			require.NoError(err)
			var record struct {
				Outputs []struct {
					Path string `json:"path"`
				} `json:"outputs"`
			}
			require.NoError(json.Unmarshal(data, &record))
			require.Len(record.Outputs, 1)
			require.Equal(live(home), record.Outputs[0].Path)
		})
	}
}
