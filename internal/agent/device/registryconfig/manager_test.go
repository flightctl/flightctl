package registryconfig_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/userutil"
	"github.com/stretchr/testify/require"
)

// Registry credentials in these unit fixtures are synthetic test data.
const (
	processHome = "/var/local/process"
	namedHome   = "/srv/custom/workload"
	dataDir     = "/var/lib/flightctl"
	secret      = "test-credential-sentinel"
	valid       = `{"name":"registry:quay.io:5000","type":"registry","registry":"quay.io:5000","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"test","password":"` + secret + `"},"consumers":[{"type":"container"},{"type":"container","user":""}]},{"scope":"team/nested","authentication":{"authType":"docker","username":"test","password":"named"},"consumers":[{"type":"container","user":"workload"}]},{"scope":"anonymous","consumers":[{"type":"container","user":"workload"}]}]}`
)

func live(home string) string { return filepath.Join(home, consts.ContainersAuthRelativePath) }

func syncError(_ []string, err error) error { return err }

func spec(t *testing.T, texts ...string) *v1beta1.DeviceSpec {
	t.Helper()
	resources := make([]v1beta1.ConfigResource, 0, len(texts))
	for _, text := range texts {
		var resource v1beta1.ConfigResource
		require.NoError(t, json.Unmarshal([]byte(text), &resource))
		resources = append(resources, resource)
	}
	return &v1beta1.DeviceSpec{ConfigResources: &resources}
}

func fixture(t *testing.T) (registryconfig.Manager, string) {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp")
	root := t.TempDir()
	for _, dir := range []string{processHome, namedHome, dataDir, "/tmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	t.Cleanup(func() { require.NoError(t, mgr.Cleanup()) })
	return mgr, root
}

func fixtureAccount(name v1beta1.Username) (userutil.Account, error) {
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid()) //nolint:gosec // effective IDs are nonnegative
	homes := map[v1beta1.Username]string{"": processHome, "workload": namedHome, "protected": dataDir, "relative": "relative/home", "missinghome": "/nonexistent", "linked": "/shared/alias/workload", "protectedalias": "/protected-alias"}
	home, ok := homes[name]
	if !ok {
		return userutil.Account{}, fs.ErrNotExist
	}
	return userutil.Account{UID: uid, GID: gid, HomeDir: home}, nil
}

func TestRegistryAuthRejectsInvalidResourcesAndTargets(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		setup          func(*testing.T, string)
	}{
		{"unknown resource", `"type":"registry"`, `"type":"other"`, nil},
		{"invalid scope", `"scope":""`, `"scope":"../invalid"`, nil},
		{"missing transport field", `"skipServerVerification":false,`, "", nil},
		{"invalid Docker auth", `"username":"test"`, `"username":""`, nil},
		{"OS consumer with a workload account", `"type":"container","user":"workload"`, `"type":"os","user":"workload"`, nil},
		{"Helm chart consumer with a path scope", `"type":"container","user":"workload"`, `"type":"helm-chart","user":"root"`, nil},
		{"Helm chart consumer with a workload account", `"type":"container","user":""`, `"type":"helm-chart","user":"workload"`, nil},
		{"Helm image consumer with a workload account", `"type":"container","user":"workload"`, `"type":"helm-image","user":"workload"`, nil},
		{"missing account", `"user":"workload"`, `"user":"unknown"`, nil},
		{"protected home", `"user":"workload"`, `"user":"protected"`, nil},
		{"relative home", `"user":"workload"`, `"user":"relative"`, nil},
		{"missing home", `"user":"workload"`, `"user":"missinghome"`, nil},
		{"home ancestor linked from a directory others can write", `"user":"workload"`, `"user":"linked"`, func(t *testing.T, root string) {
			shared := filepath.Join(root, "shared")
			require.NoError(t, os.Mkdir(shared, 0o700))
			require.NoError(t, os.Chmod(shared, 0o777))
			require.NoError(t, os.Symlink("../srv/custom", filepath.Join(shared, "alias")))
		}},
		{"home linked into the protected directory", `"user":"workload"`, `"user":"protectedalias"`, func(t *testing.T, root string) {
			require.NoError(t, os.Symlink(strings.TrimPrefix(dataDir, "/"), filepath.Join(root, "protected-alias")))
		}},
		{"linked config directory", "", "", func(t *testing.T, root string) {
			require.NoError(t, os.Symlink(filepath.Join(root, dataDir), filepath.Join(root, namedHome, ".config")))
		}},
		{"linked containers directory", "", "", func(t *testing.T, root string) {
			path := filepath.Dir(filepath.Join(root, live(namedHome)))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.Symlink(filepath.Join(root, dataDir), path))
		}},
		{"linked auth file", "", "", func(t *testing.T, root string) {
			path := filepath.Join(root, live(namedHome))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.Symlink(filepath.Join(root, live(processHome)), path))
		}},
		{"conflicting scope", `{"scope":"anonymous"`, `{"scope":"team/nested","authentication":{"authType":"docker","username":"test","password":"conflict"}`, nil},
	} {
		t.Run("When input contains "+tc.name+" it should reject before staging or changing files", func(t *testing.T) {
			mgr, root := fixture(t)
			current := filepath.Join(root, live(processHome))
			require.NoError(t, os.MkdirAll(filepath.Dir(current), 0o700))
			require.NoError(t, os.WriteFile(current, []byte("current bytes"), 0o600))
			if tc.setup != nil {
				tc.setup(t, root)
			}
			desired := spec(t, strings.ReplaceAll(valid, tc.from, tc.to))
			for _, err := range []error{mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired), syncError(mgr.Sync(t.Context(), desired))} {
				require.ErrorIs(t, err, deviceerrors.ErrInvalidConfigResource)
				require.NotContains(t, err.Error(), secret)
			}
			contents, err := os.ReadFile(current)
			require.NoError(t, err)
			require.Equal(t, "current bytes", string(contents))
			staged, err := os.ReadDir(filepath.Join(root, "tmp"))
			require.NoError(t, err)
			require.Empty(t, staged)
			require.NoFileExists(t, filepath.Join(root, "/home/unknown", consts.ContainersAuthRelativePath))
		})
	}
}

func assertAuth(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	stat := info.Sys().(*syscall.Stat_t)
	require.Equal(t, os.Geteuid(), int(stat.Uid))
	require.Equal(t, os.Getegid(), int(stat.Gid))
	want := map[string]map[string]string{}
	for key, credential := range entries {
		want[key] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(credential))}
	}
	expected, err := json.Marshal(map[string]any{"auths": want})
	require.NoError(t, err)
	actual, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(actual))
}

func TestRegistryAuthLifecycle(t *testing.T) {
	mgr, root := fixture(t)
	desired := spec(t, valid)
	processFile, namedFile := live(processHome), live(namedHome)
	processAuth := map[string]string{"quay.io:5000": "test:" + secret}
	namedAuth := map[string]string{"quay.io:5000/team/nested": "test:named"}

	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	processStage, ok := mgr.StagedPath(processFile)
	require.True(t, ok)
	namedStage, ok := mgr.StagedPath(namedFile)
	require.True(t, ok)
	require.NotEqual(t, processStage, namedStage)
	require.NotContains(t, processStage, secret)
	assertAuth(t, processStage, processAuth)
	assertAuth(t, namedStage, namedAuth)
	for _, path := range []string{processStage, namedStage} {
		info, err := os.Stat(filepath.Dir(path))
		require.NoError(t, err)
		require.Equal(t, fs.FileMode(0o711), info.Mode().Perm())
		require.Equal(t, os.Geteuid(), int(info.Sys().(*syscall.Stat_t).Uid))
	}
	require.NoFileExists(t, filepath.Join(root, processFile))
	require.NoFileExists(t, filepath.Join(root, namedFile))
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	again, ok := mgr.StagedPath(processFile)
	require.True(t, ok)
	require.Equal(t, processStage, again)

	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	require.FileExists(t, processStage)
	require.FileExists(t, namedStage)
	assertAuth(t, filepath.Join(root, processFile), processAuth)
	assertAuth(t, filepath.Join(root, namedFile), namedAuth)
	require.NoError(t, mgr.AfterUpdate(t.Context(), desired))
	require.NoFileExists(t, processStage)
	require.NoFileExists(t, namedStage)
	_, ok = mgr.StagedPath(processFile)
	require.False(t, ok)
	info, err := os.Stat(filepath.Dir(filepath.Join(root, namedFile)))
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o700), info.Mode().Perm())
	record, err := os.ReadFile(filepath.Join(root, dataDir, "registry-config/outputs.json"))
	require.NoError(t, err)
	var journal struct {
		Version int `json:"version"`
	}
	require.NoError(t, json.Unmarshal(record, &journal))
	require.Equal(t, 1, journal.Version)
	require.Contains(t, string(record), namedFile)
	require.NotContains(t, string(record), secret)

	fewer := strings.ReplaceAll(valid, `,{"type":"container","user":""}`, "")
	before, err := os.Stat(filepath.Join(root, processFile))
	require.NoError(t, err)
	require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, fewer))))
	after, err := os.Stat(filepath.Join(root, processFile))
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))

	removed := strings.ReplaceAll(fewer, `"authentication":{"authType":"docker","username":"test","password":"`+secret+`"},`, "")
	require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, removed))))
	require.NoFileExists(t, filepath.Join(root, processFile))
	assertAuth(t, filepath.Join(root, namedFile), namedAuth)
	restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(func(name v1beta1.Username) (userutil.Account, error) {
		t.Errorf("withdrawal looked up account %q", name)
		return userutil.Account{}, fs.ErrNotExist
	}))
	require.NoError(t, syncError(restarted.Sync(t.Context(), &v1beta1.DeviceSpec{})))
	require.NoFileExists(t, filepath.Join(root, namedFile))
}

func TestRegistryAuthPreservesExactAuthoredDestination(t *testing.T) {
	mgr, root := fixture(t)
	current, desired := spec(t, valid), spec(t, valid)
	require.NoError(t, syncError(mgr.Sync(t.Context(), current)))
	path := live(namedHome)
	var err error
	const authored = `{"auths":{}}`
	desired.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: path, Content: authored}})
	require.NoError(t, err)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), current, desired))
	_, ok := mgr.StagedPath(path)
	require.False(t, ok)
	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	// Ordinary config replaces the generated file during handover.
	require.NoError(t, os.Remove(filepath.Join(root, path)))
	require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(authored), 0o600))
	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t))))
	data, err := os.ReadFile(filepath.Join(root, path))
	require.NoError(t, err)
	require.Equal(t, authored, string(data))
}

func TestRegistryAuthAuthoredHandover(t *testing.T) {
	primary := live(namedHome)
	for _, tc := range []struct {
		name, path string
		keepLive   bool
	}{
		{name: "When an authored path resolves to the generated home path it should preserve the authored file", path: namedHome + "/.config/./containers/auth.json", keepLive: true},
		{name: "When the fallback path is authored it should withdraw the earlier generated file", path: namedHome + "/.docker/config.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			current := spec(t, valid)
			paths, err := mgr.Sync(t.Context(), current)
			require.NoError(t, err)
			require.ElementsMatch(t, []string{primary, live(processHome)}, paths)
			const authored = "{ \"auths\": {} }\n"
			authoredPath := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(authoredPath), 0o700))
			if tc.keepLive {
				require.NoError(t, os.Remove(authoredPath))
			}
			require.NoError(t, os.WriteFile(authoredPath, []byte(authored), 0o600))
			desired := spec(t, strings.ReplaceAll(valid, secret, "rotated"))
			desired.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: tc.path, Content: authored}})
			require.NoError(t, err)
			require.NoError(t, mgr.BeforeUpdate(t.Context(), current, desired))
			if !tc.keepLive {
				assertAuth(t, filepath.Join(root, primary), map[string]string{"quay.io:5000/team/nested": "test:named"})
			}
			_, ok := mgr.StagedPath(primary)
			require.False(t, ok)
			processStage, ok := mgr.StagedPath(live(processHome))
			require.True(t, ok)
			assertAuth(t, processStage, map[string]string{"quay.io:5000": "test:rotated"})
			paths, err = mgr.Sync(t.Context(), desired)
			require.NoError(t, err)
			require.Equal(t, []string{live(processHome)}, paths)
			got, err := os.ReadFile(authoredPath)
			require.NoError(t, err)
			require.Equal(t, authored, string(got))
			if !tc.keepLive {
				require.NoFileExists(t, filepath.Join(root, primary))
			}
			paths, err = mgr.Sync(t.Context(), spec(t, valid))
			require.NoError(t, err)
			require.Contains(t, paths, primary)
			assertAuth(t, filepath.Join(root, primary), map[string]string{"quay.io:5000/team/nested": "test:named"})
		})
	}
}

func TestRegistryAuthStagesAuthoredBytesForAccount(t *testing.T) {
	mgr, _ := fixture(t)
	const authored = "{ \"auths\": {} }\n"
	staged, err := mgr.StageAuthoredAuth("workload", []byte(authored))
	require.NoError(t, err)
	bytes, err := os.ReadFile(staged)
	require.NoError(t, err)
	require.Equal(t, authored, string(bytes))
	info, err := os.Stat(staged)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, mgr.Cleanup())
	require.NoFileExists(t, staged)
	_, err = mgr.StageAuthoredAuth("unknown", []byte(authored))
	require.ErrorIs(t, err, deviceerrors.ErrInvalidConfigResource)
}

func TestRegistryAuthRequiresOutputRecord(t *testing.T) {
	mgr, root := fixture(t)
	path := filepath.Join(root, dataDir, "registry-config")
	require.NoError(t, os.WriteFile(path, []byte("not a directory"), 0o600))
	t.Cleanup(func() { require.NoError(t, os.Remove(path)) })
	require.Error(t, syncError(mgr.Sync(t.Context(), spec(t, valid))))
	require.Error(t, mgr.Cleanup())
	require.NoFileExists(t, filepath.Join(root, live(processHome)))
	require.NoFileExists(t, filepath.Join(root, live(namedHome)))
}

func TestRegistryAuthWithdrawalRefusesUnsafeReplacements(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(target, path string) error
	}{
		{name: "When the destination is a symlink it should refuse withdrawal", replace: os.Symlink},
		{name: "When the destination is a hard-linked file it should refuse withdrawal", replace: os.Link},
		{name: "When the destination is a directory it should refuse withdrawal", replace: func(_, path string) error {
			return os.Mkdir(path, 0o700)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, valid))))
			path := filepath.Join(root, live(namedHome))
			target := filepath.Join(filepath.Dir(path), "other-auth.json")
			require.NoError(t, os.WriteFile(target, []byte("unrelated"), 0o600))
			require.NoError(t, os.Remove(path))
			require.NoError(t, tc.replace(target, path))
			before, err := os.Lstat(path)
			require.NoError(t, err)

			require.ErrorIs(t, syncError(mgr.Sync(t.Context(), spec(t))), deviceerrors.ErrUnsafeFileType)
			after, err := os.Lstat(path)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after))
			contents, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "unrelated", string(contents))
		})
	}
}

func TestRegistryAuthKeepsOtherEntriesForTheSameUser(t *testing.T) {
	mgr, root := fixture(t)
	// Use a different synthetic credential to distinguish the two fixture registries.
	const otherPort = `{"name":"registry:quay.io:5001","type":"registry","registry":"quay.io:5001","scheme":"https","skipServerVerification":false,"access":[{"scope":"team/nested","authentication":{"authType":"docker","username":"test","password":"alternate"},"consumers":[{"type":"container","user":"workload"}]}]}`
	path := live(namedHome)
	desired := spec(t, valid, otherPort)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	stage, ok := mgr.StagedPath(path)
	require.True(t, ok)
	assertAuth(t, stage, map[string]string{
		"quay.io:5000/team/nested": "test:named",
		"quay.io:5001/team/nested": "test:alternate",
	})
	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, otherPort))))
	assertAuth(t, filepath.Join(root, path), map[string]string{"quay.io:5001/team/nested": "test:alternate"})
	require.NoFileExists(t, filepath.Join(root, live(processHome)))
}

func TestRegistryAuthRejectsUnusableStaging(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "When the staging parent is missing it should fail before exposing auth", setup: func(t *testing.T, dir string) {
			require.NoError(t, os.Remove(dir))
		}},
		{name: "When the staging parent is writable without the sticky bit it should refuse it", setup: func(t *testing.T, dir string) {
			require.NoError(t, os.Chmod(dir, 0o777))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			tc.setup(t, filepath.Join(root, "tmp"))
			err := mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, spec(t, valid))
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
			_, ok := mgr.StagedPath(live(processHome))
			require.False(t, ok)
			require.NoFileExists(t, filepath.Join(root, live(processHome)))
			require.Empty(t, stagedDirectories(t, root))
		})
	}
}

func TestRegistryAuthCancelledBeforeUpdateLeavesExistingState(t *testing.T) {
	mgr, root := fixture(t)
	desired := spec(t, valid)
	require.NoError(t, syncError(mgr.Sync(t.Context(), desired)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, mgr.BeforeUpdate(ctx, &v1beta1.DeviceSpec{}, spec(t, strings.ReplaceAll(valid, secret, "rotated"))), context.Canceled)
	require.Empty(t, stagedDirectories(t, root))
	assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"quay.io:5000": "test:" + secret})
}

func stagedDirectories(t *testing.T, root string) []fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "tmp"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return entries
}

func TestRegistryAuthIdentifiesLivePublications(t *testing.T) {
	for _, tc := range []struct {
		name      string
		published bool
		replace   bool
		managed   bool
	}{
		{name: "When an auth file has no publication record it should be unmanaged"},
		{name: "When an auth file matches a live publication it should be managed", published: true, managed: true},
		{name: "When a manual file replaces a publication it should be unmanaged", published: true, replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := live(processHome)
			if tc.published {
				require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, valid))))
			}
			if !tc.published || tc.replace {
				abs := filepath.Join(root, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o700))
				replaceAuthFile(t, abs, []byte(`{"auths":{}}`))
			}
			managed, err := mgr.IsManagedAuth(path)
			require.NoError(t, err)
			require.Equal(t, tc.managed, managed)
		})
	}
}

func TestRegistryAuthRejectsInvalidOutputRecord(t *testing.T) {
	for _, tc := range []struct{ name, record, message string }{
		{"When the record version is unknown it should preserve existing auth", `{"version":99,"outputs":[]}`, "invalid registry configuration output record"},
		{"When a record points outside a home it should preserve existing auth", `{"version":1,"outputs":[{"path":"/.config/containers/auth.json","uid":0,"gid":0,"installed":"synthetic-marker"}]}`, "invalid destination"},
		{"When a record lacks publication markers it should preserve existing auth", `{"version":1,"outputs":[{"path":"/var/local/process/.config/containers/auth.json","uid":0,"gid":0}]}`, "invalid publication markers"},
		{"When a record names an unknown output kind it should preserve existing auth", `{"version":1,"outputs":[{"kind":"unknown","path":"/var/local/process/.config/containers/auth.json","uid":0,"gid":0,"installed":"synthetic-marker"}]}`, "invalid destination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			require.NoError(t, syncError(mgr.Sync(t.Context(), spec(t, valid))))
			require.NoError(t, os.WriteFile(filepath.Join(root, dataDir, "registry-config/outputs.json"), []byte(tc.record), 0o600))
			managed, err := mgr.IsManagedAuth(live(processHome))
			require.ErrorContains(t, err, tc.message)
			require.False(t, managed)
			require.ErrorContains(t, syncError(mgr.Sync(t.Context(), spec(t, strings.ReplaceAll(valid, secret, "rotated")))), tc.message)
			assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{"quay.io:5000": "test:" + secret})
		})
	}
}

func TestRegistryAuthRetainsStagingUntilCleanup(t *testing.T) {
	mgr, _ := fixture(t)
	desired := spec(t, valid)
	path := live(processHome)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, desired))
	old, ok := mgr.StagedPath(path)
	require.True(t, ok)
	updated := strings.ReplaceAll(valid, secret, "rotated")
	updated = strings.ReplaceAll(updated, `"scheme":"https","skipServerVerification":false`, `"scheme":"http","skipServerVerification":true`)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, spec(t, updated)))
	newPath, ok := mgr.StagedPath(path)
	require.True(t, ok)
	require.NotEqual(t, old, newPath)
	assertAuth(t, old, map[string]string{"quay.io:5000": "test:" + secret})
	assertAuth(t, newPath, map[string]string{"quay.io:5000": "test:rotated"})
	require.NoError(t, mgr.Cleanup())
	require.NoFileExists(t, old)
	require.NoFileExists(t, newPath)
	_, ok = mgr.StagedPath(path)
	require.False(t, ok)
}
