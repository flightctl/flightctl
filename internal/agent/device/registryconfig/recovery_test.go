package registryconfig_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/userutil"
	"github.com/stretchr/testify/require"
)

func TestRegistryTrustSupersession(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			name := "prepare and commit"
			if rollback {
				name = "prepare and roll back"
			}
			if restart {
				name += " after restart"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				mgr, root := trustFixture(t)
				committed, provisional, selected := testCA(t, "committed"), testCA(t, "provisional"), testCA(t, "selected")
				const stableHost = "stable.example.com"
				const restoreHost = "restore.example.com"
				const dropHost = "drop.example.com"
				const replaceHost = "replace.example.com"
				const authoredHost = "authored.example.com"
				path := func(host string) string { return filepath.Join(root, caPath(host)) }
				current := registrySpec(t, endpoint{registry: stableHost, ca: committed}, endpoint{registry: restoreHost, ca: committed})
				require.NoError(t, syncError(mgr.Sync(ctx, current)))
				stable := statFile(t, path(stableHost))
				first := registrySpec(t, endpoint{registry: restoreHost, ca: provisional}, endpoint{registry: dropHost, ca: provisional},
					endpoint{registry: replaceHost, ca: provisional}, endpoint{registry: authoredHost, ca: provisional})
				require.NoError(t, mgr.BeforeUpdate(ctx, current, first))
				assertSystemFile(t, path(restoreHost), provisional)
				assertSystemFile(t, path(dropHost), provisional)

				if restart {
					mgr = registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
					t.Cleanup(func() { require.NoError(t, mgr.Cleanup()) })
				}
				next := withAuthored(t, registrySpec(t, endpoint{registry: replaceHost, ca: selected}, endpoint{registry: dropHost}),
					v1beta1.FileSpec{Path: caPath(authoredHost), Content: "authored CA"})
				require.NoError(t, mgr.BeforeUpdate(ctx, current, next))
				assertSystemFile(t, path(restoreHost), committed)
				assertSystemFile(t, path(replaceHost), selected)
				assertSystemFile(t, path(authoredHost), provisional)
				require.NoDirExists(t, filepath.Dir(path(dropHost)))
				require.True(t, os.SameFile(stable, statFile(t, path(stableHost))))

				if rollback {
					require.NoError(t, syncError(mgr.Sync(ctx, current)))
					require.True(t, os.SameFile(stable, statFile(t, path(stableHost))))
					assertSystemFile(t, path(restoreHost), committed)
					require.NoFileExists(t, path(replaceHost))
					require.NoFileExists(t, path(authoredHost))
				} else {
					installed := statFile(t, path(replaceHost))
					outputs, err := mgr.Sync(ctx, next)
					require.NoError(t, err)
					require.Equal(t, []string{caPath(replaceHost)}, outputs)
					require.True(t, os.SameFile(installed, statFile(t, path(replaceHost))))
					require.NoFileExists(t, path(restoreHost))
					require.NoFileExists(t, path(stableHost))
				}
			})
		}
	}
}

func TestRegistryTrustRecoveryAtAuthoredPath(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		currentAuthored, handoverDone bool
	}{
		{name: "When selected intent authors a previously generated CA it should restore committed trust before pulls"},
		{name: "When committed intent authors the CA it should leave restoration to ordinary config", currentAuthored: true},
		{name: "When ordinary config replaced the CA it should keep the authored replacement", handoverDone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, root := trustFixture(t)
			const host = "authored.example.com"
			path := caPath(host)
			committed, provisional, authored := testCA(t, "committed"), testCA(t, "provisional"), testCA(t, "authored")
			factory := fileio.NewReadWriterFactory(root)
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			controller := config.NewController(rw, dataDir, log.NewPrefixLogger("handover"))
			file := v1beta1.FileSpec{Path: path, Content: string(authored), User: v1beta1.Username(strconv.Itoa(os.Geteuid())), Group: strconv.Itoa(os.Getegid())}
			current := registrySpec(t, endpoint{registry: host, ca: committed})
			if tc.currentAuthored {
				current = withAuthored(t, &v1beta1.DeviceSpec{}, file)
				require.NoError(t, controller.Sync(ctx, &v1beta1.DeviceSpec{}, current))
			}
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			older := registrySpec(t, endpoint{registry: host, ca: provisional})
			require.NoError(t, mgr.BeforeUpdate(ctx, current, older))
			assertSystemFile(t, rw.PathFor(path), provisional)

			selected := withAuthored(t, &v1beta1.DeviceSpec{}, file)
			want := committed
			if tc.currentAuthored {
				want = provisional
			}
			if tc.handoverDone {
				outputs, err := mgr.Sync(ctx, selected)
				require.NoError(t, err)
				require.NoError(t, controller.Sync(ctx, current, selected, config.WithHandlerOutputPaths(outputs)))
				want = authored
			}
			before := statFile(t, rw.PathFor(path))
			restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			require.NoError(t, restarted.BeforeUpdate(ctx, current, selected))
			got, err := rw.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, want, got)
			if tc.handoverDone {
				require.True(t, os.SameFile(before, statFile(t, rw.PathFor(path))))
			}
		})
	}
}

func TestRegistryAuthRecoveryAfterInterruptedCommit(t *testing.T) {
	const oldPassword, interruptedPassword, selectedPassword = "committed", "interrupted", "selected"
	for _, tc := range []struct {
		name, current, selected, wantLive string
		accountUnavailable, authored      bool
		applied, localReplacement         bool
	}{
		{name: "When selected access is anonymous it should withdraw uncommitted auth before fallback lookup"},
		{name: "When committed auth was rotated it should restore committed auth", current: oldPassword, wantLive: oldPassword},
		{name: "When a local file replaces committed auth it should restore the managed credentials", current: oldPassword, wantLive: oldPassword, localReplacement: true},
		{name: "When selected intent generates auth at the same path it should stage auth without modifying the live file", selected: selectedPassword, wantLive: interruptedPassword},
		{name: "When the interrupted version is reselected it should leave live auth for sync", selected: interruptedPassword, wantLive: interruptedPassword},
		{name: "When the previously applied version is reselected it should preserve auth and CA inodes", selected: interruptedPassword, wantLive: interruptedPassword, applied: true},
		{name: "When a committed account is unavailable it should keep live auth and restore trust", current: oldPassword, wantLive: interruptedPassword, accountUnavailable: true},
		{name: "When committed intent authors auth it should leave restoration to ordinary config", wantLive: interruptedPassword, authored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, root := trustFixture(t)
			const host = "interrupted.example.com"
			user := v1beta1.Username("workload")
			path := live(namedHome)
			liveAuth := filepath.Join(root, path)
			liveCA := filepath.Join(root, caPath(host))
			oldCA, newCA := testCA(t, "committed"), testCA(t, "interrupted")
			factory := fileio.NewReadWriterFactory(root)
			current := registrySpec(t, endpoint{registry: host, ca: oldCA, user: &user, password: tc.current})
			if tc.authored {
				const authored = `{"auths":{}}`
				current = withAuthored(t, current, v1beta1.FileSpec{Path: path, Content: authored})
				require.NoError(t, os.MkdirAll(filepath.Dir(liveAuth), 0o700))
				require.NoError(t, os.WriteFile(liveAuth, []byte(authored), 0o600))
			}
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			older := registrySpec(t, endpoint{registry: host, ca: newCA, user: &user, password: interruptedPassword})
			require.NoError(t, mgr.BeforeUpdate(ctx, current, older))
			if tc.applied {
				require.NoError(t, syncError(mgr.Sync(ctx, older)))
			} else {
				interrupted := errors.New("interrupted after live auth replacement")
				breaking := registryconfig.NewManager(func(name v1beta1.Username) (fileio.ReadWriter, error) {
					rw, err := factory(name)
					return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
						if err := write(); err != nil {
							return err
						}
						if filepath.Join(dir, name) == path {
							return interrupted
						}
						return nil
					}}, err
				}, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				require.ErrorIs(t, syncError(breaking.Sync(ctx, older)), interrupted)
			}
			assertAuth(t, liveAuth, map[string]string{host: "test:" + interruptedPassword})
			if tc.localReplacement {
				require.NoError(t, os.Remove(liveAuth))
				require.NoError(t, os.WriteFile(liveAuth, []byte(`{"auths":{}}`), 0o600))
			}
			authBefore, caBefore := statFile(t, liveAuth), statFile(t, liveCA)
			restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(func(name v1beta1.Username) (userutil.Account, error) {
				if tc.accountUnavailable {
					return userutil.Account{}, errors.New("committed account is unavailable")
				}
				return fixtureAccount(name)
			}))
			selected := older
			if tc.selected != interruptedPassword {
				selected = registrySpec(t, endpoint{registry: host, user: &user, password: tc.selected})
			}
			if tc.accountUnavailable {
				selected = &v1beta1.DeviceSpec{}
			}
			require.NoError(t, restarted.BeforeUpdate(ctx, current, selected))
			if tc.selected == interruptedPassword {
				require.True(t, os.SameFile(caBefore, statFile(t, liveCA)))
			} else {
				assertSystemFile(t, liveCA, oldCA)
			}
			if tc.wantLive == "" {
				resolver := dependency.NewPullConfigResolver(log.NewPrefixLogger("recovery"), factory, dependency.WithGeneratedConfigSource(restarted))
				resolver.BeforeUpdate(selected)
				options := resolver.Options(dependency.PullConfigSpec{
					Paths: registryconfig.ContainerAuthPaths(namedHome), OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true, User: user,
				})
				require.Empty(t, options(), "an anonymous pull must not inherit superseded live auth")
				require.NoFileExists(t, liveAuth)
			} else {
				assertAuth(t, liveAuth, map[string]string{host: "test:" + tc.wantLive})
				if tc.wantLive == interruptedPassword {
					require.True(t, os.SameFile(authBefore, statFile(t, liveAuth)))
				}
			}
			staged, ok := restarted.StagedPath(path)
			require.Equal(t, tc.selected != "" && !tc.applied, ok)
			if ok {
				assertAuth(t, staged, map[string]string{host: "test:" + tc.selected})
			}
		})
	}
}

func TestRegistryAuthPreservesReplacementUntilApproval(t *testing.T) {
	mgr, root := fixture(t)
	ctx := t.Context()
	current, superseded := spec(t), spec(t, valid)
	require.NoError(t, syncError(mgr.Sync(ctx, superseded)))
	path := filepath.Join(root, live(processHome))
	assertAuth(t, path, map[string]string{"quay.io:5000": "test:" + secret})

	require.NoError(t, os.Remove(path))
	const replacement = `{"auths":{}}`
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o600))

	restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	selected := spec(t)
	require.NoError(t, restarted.BeforeUpdate(ctx, current, selected))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, replacement, string(got))

	require.NoError(t, syncError(restarted.Sync(ctx, selected)))
	require.NoFileExists(t, path)
}

func TestRegistryTrustPreservesReplacementUntilApproval(t *testing.T) {
	mgr, root := trustFixture(t)
	ctx := t.Context()
	const host = "superseded.example.com"
	provisional, replacement := testCA(t, "provisional"), testCA(t, "local")
	empty := &v1beta1.DeviceSpec{}
	older := registrySpec(t, endpoint{registry: host, ca: provisional})
	require.NoError(t, mgr.BeforeUpdate(ctx, empty, older))
	path := filepath.Join(root, caPath(host))
	assertSystemFile(t, path, provisional)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, replacement, 0o600))
	before := statFile(t, path)

	restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	require.NoError(t, restarted.BeforeUpdate(ctx, empty, empty))
	require.True(t, os.SameFile(before, statFile(t, path)))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, replacement, got)

	require.NoError(t, syncError(restarted.Sync(ctx, empty)))
	require.NoDirExists(t, filepath.Dir(path))
}

func TestRegistryAuthoredHandoverWithHardLinkedOutput(t *testing.T) {
	const host = "handover.example.com"
	for _, tc := range []struct {
		name, path string
		auth       bool
	}{
		{name: "When a hard link occupies the auth destination it should hand over to authored config", path: live(processHome), auth: true},
		{name: "When a hard link occupies the CA destination it should hand over to authored config", path: caPath(host)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, root := trustFixture(t)
			current := spec(t, valid)
			if !tc.auth {
				current = registrySpec(t, endpoint{registry: host, ca: testCA(t, "committed")})
			}
			require.NoError(t, syncError(mgr.Sync(ctx, current)))
			path, other := filepath.Join(root, tc.path), filepath.Join(root, "local")
			const local, authored = "local content", "authored content"
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.WriteFile(other, []byte(local), 0o600))
			require.NoError(t, os.Link(other, path))
			selected := withAuthored(t, &v1beta1.DeviceSpec{}, v1beta1.FileSpec{
				Path: tc.path, Content: authored, User: v1beta1.Username(strconv.Itoa(os.Geteuid())), Group: strconv.Itoa(os.Getegid()),
			})
			factory := fileio.NewReadWriterFactory(root)
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			controller := config.NewController(rw, dataDir, log.NewPrefixLogger("handover"))
			restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			require.NoError(t, restarted.BeforeUpdate(ctx, current, selected))
			outputs, err := restarted.Sync(ctx, selected)
			require.NoError(t, err)
			require.NotContains(t, outputs, tc.path)
			require.True(t, os.SameFile(statFile(t, other), statFile(t, path)))
			require.NoError(t, controller.Sync(ctx, current, selected, config.WithHandlerOutputPaths(outputs)))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, authored, string(got))
			got, err = os.ReadFile(other)
			require.NoError(t, err)
			require.Equal(t, local, string(got))
		})
	}
}

func TestRegistryStagingRecovery(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cleanup     bool
		missing     bool
		interrupted bool
	}{
		{name: "When preparation resumes it should replace orphaned staging"},
		{name: "When cleanup runs after restart it should remove orphaned staging", cleanup: true},
		{name: "When the staging directory is already missing it should clear the journal", cleanup: true, missing: true},
		{name: "When a staged write was interrupted it should remove the temporary file", interrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, root := fixture(t)
			current, desired := &v1beta1.DeviceSpec{}, spec(t, valid)
			factory := fileio.NewReadWriterFactory(root)
			if tc.interrupted {
				interrupted := errors.New("staging interrupted")
				mgr = registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
					rw, err := factory(user)
					return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
						if filepath.Dir(dir) == "/tmp" && name == "auth.json" {
							require.NoError(t, os.WriteFile(rw.PathFor(filepath.Join(dir, ".pending-auth")), []byte("partial"), 0o600))
							return interrupted
						}
						return write()
					}}, err
				}, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				require.ErrorIs(t, mgr.BeforeUpdate(ctx, current, desired), interrupted)
			} else {
				require.NoError(t, mgr.BeforeUpdate(ctx, current, desired))
			}
			entries := stagedDirectories(t, root)
			require.NotEmpty(t, entries)
			journal := filepath.Join(root, dataDir, "registry-config/staging.json")
			data, err := os.ReadFile(journal)
			require.NoError(t, err)
			var record map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &record))
			require.Len(t, record, 2)
			require.JSONEq(t, `1`, string(record["version"]))
			var recorded []map[string]string
			require.NoError(t, json.Unmarshal(record["staging"], &recorded))
			want := make([]map[string]string, 0, len(entries))
			for _, entry := range entries {
				want = append(want, map[string]string{"base": "/tmp", "dir": entry.Name()})
			}
			require.ElementsMatch(t, want, recorded)
			require.Equal(t, os.FileMode(0o600), statFile(t, journal).Mode().Perm())
			if tc.missing {
				for _, entry := range entries {
					require.NoError(t, os.RemoveAll(filepath.Join(root, "tmp", entry.Name())))
				}
			}

			restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
			if tc.cleanup {
				require.NoError(t, restarted.Cleanup())
				require.NoFileExists(t, journal)
			} else {
				require.NoError(t, restarted.BeforeUpdate(ctx, current, desired))
				staged, ok := restarted.StagedPath(live(processHome))
				require.True(t, ok)
				assertAuth(t, staged, map[string]string{"quay.io:5000": "test:" + secret})
			}
			for _, entry := range entries {
				require.NoDirExists(t, filepath.Join(root, "tmp", entry.Name()))
			}
		})
	}
}

func TestRegistryStagingRequiresDurableJournal(t *testing.T) {
	_, root := fixture(t)
	factory := fileio.NewReadWriterFactory(root)
	interrupted := errors.New("staging journal write interrupted")
	mgr := registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
		rw, err := factory(user)
		return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
			if name == "staging.json" {
				return interrupted
			}
			return write()
		}}, err
	}, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	require.ErrorIs(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, spec(t, valid)), interrupted)
	require.Empty(t, stagedDirectories(t, root))
	_, exists := mgr.StagedPath(live(processHome))
	require.False(t, exists)
}

func TestRegistryStagingRecoveryRefusesUnsafeRecords(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{name: "unknown version", data: `{"version":99}`},
		{name: "invalid base", data: `{"version":1,"staging":[{"base":"/tmp/../tmp","dir":"flightctl-registry-auth-ABCDEFGHIJKLMNOPQRSTUVWXYZ"}]}`},
		{name: "invalid directory name", data: `{"version":1,"staging":[{"base":"/tmp","dir":"../other"}]}`},
		{name: "nested staging name", data: `{"version":1,"staging":[{"base":"/tmp","dir":"flightctl-registry-auth-other/nested"}]}`},
		{name: "unrelated directory name", data: `{"version":1,"staging":[{"base":"/tmp","dir":"other"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := fixture(t)
			path := filepath.Join(root, dataDir, "registry-config/staging.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			t.Cleanup(func() { require.NoError(t, os.Remove(path)) })
			require.ErrorContains(t, mgr.BeforeUpdate(t.Context(), &v1beta1.DeviceSpec{}, spec(t, valid)), "invalid registry staging journal")
			require.Empty(t, stagedDirectories(t, root))
		})
	}
}

func TestRegistryStagingRecoveryUsesRecordedName(t *testing.T) {
	mgr, root := fixture(t)
	const name = "flightctl-registry-auth-short"
	staging := filepath.Join(root, "tmp", name)
	journal := filepath.Join(root, dataDir, "registry-config/staging.json")
	require.NoError(t, os.Mkdir(staging, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(journal), 0o700))
	require.NoError(t, os.WriteFile(journal, []byte(`{"version":1,"staging":[{"base":"/tmp","dir":"`+name+`"}]}`), 0o600))

	empty := &v1beta1.DeviceSpec{}
	require.NoError(t, mgr.BeforeUpdate(t.Context(), empty, empty))
	require.NoDirExists(t, staging)
	require.NoFileExists(t, journal)
}

func TestRegistryStagingRecoveryPreservesReplacement(t *testing.T) {
	mgr, root := fixture(t)
	ctx := t.Context()
	empty := &v1beta1.DeviceSpec{}
	require.NoError(t, mgr.BeforeUpdate(ctx, empty, spec(t, valid)))
	staged, ok := mgr.StagedPath(live(processHome))
	require.True(t, ok)
	dir := filepath.Dir(staged)
	require.NoError(t, os.Remove(staged))
	require.NoError(t, os.Remove(dir))
	target := filepath.Join(root, "unrelated")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Symlink(target, dir))

	restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	require.NoError(t, restarted.BeforeUpdate(ctx, empty, empty))
	require.NoFileExists(t, filepath.Join(root, dataDir, "registry-config/staging.json"))
	linked, err := os.Readlink(dir)
	require.NoError(t, err)
	require.Equal(t, target, linked)
	require.DirExists(t, target)
}

func TestRegistryStagingRecoveryRetainsFailedCleanup(t *testing.T) {
	mgr, root := fixture(t)
	current, desired := &v1beta1.DeviceSpec{}, spec(t, valid)
	require.NoError(t, mgr.BeforeUpdate(t.Context(), current, desired))
	path, ok := mgr.StagedPath(live(processHome))
	require.True(t, ok)
	tmp := filepath.Join(root, "tmp")
	for _, tc := range []struct{ name, kind string }{
		{name: "When the parent is writable without the sticky bit it should defer cleanup", kind: "writable"},
		{name: "When a file replaces the parent it should defer cleanup", kind: "file"},
		{name: "When a symlink replaces the parent it should defer cleanup", kind: "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := tmp + ".saved"
			if tc.kind == "writable" {
				require.NoError(t, os.Chmod(tmp, 0o777))
				t.Cleanup(func() { require.NoError(t, os.Chmod(tmp, 0o700)) })
			} else {
				require.NoError(t, os.Rename(tmp, saved))
				if tc.kind == "symlink" {
					require.NoError(t, os.Symlink(saved, tmp))
				} else {
					require.NoError(t, os.WriteFile(tmp, []byte("replacement"), 0o600))
				}
				t.Cleanup(func() {
					require.NoError(t, os.Remove(tmp))
					require.NoError(t, os.Rename(saved, tmp))
				})
				require.FileExists(t, filepath.Join(saved, filepath.Base(filepath.Dir(path)), filepath.Base(path)))
			}
			restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			unrelated := &v1beta1.DeviceSpec{}
			require.NoError(t, restarted.BeforeUpdate(t.Context(), current, unrelated))
			require.NoError(t, syncError(restarted.Sync(t.Context(), unrelated)))
			require.NoError(t, restarted.AfterUpdate(t.Context(), unrelated))
			require.ErrorContains(t, restarted.Cleanup(), "untrusted registry authentication staging directory")
			require.ErrorContains(t, restarted.BeforeUpdate(t.Context(), current, desired), "untrusted registry authentication staging directory")
			journal := filepath.Join(root, dataDir, "registry-config/staging.json")
			data, err := os.ReadFile(journal)
			require.NoError(t, err)
			require.Contains(t, string(data), filepath.Base(filepath.Dir(path)))
		})
	}
	require.FileExists(t, path)
	require.NoError(t, mgr.Cleanup())
	require.NoFileExists(t, path)
	require.NoFileExists(t, filepath.Join(root, dataDir, "registry-config/staging.json"))
}

func TestRegistryRecoveryAfterInterruptedNativeChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		operation  string
		afterWrite bool
	}{
		{name: "When a CA restore is interrupted it should resume supersession", operation: "restore"},
		{name: "When supersession withdrawal is interrupted it should retry the removal", operation: "withdraw", afterWrite: true},
		{name: "When commit stops before auth replacement it should complete or roll back", operation: "commit"},
		{name: "When commit stops after auth replacement it should complete or roll back", operation: "commit", afterWrite: true},
	} {
		for _, rollback := range []bool{false, true} {
			name := tc.name + "/resume"
			if rollback {
				name = tc.name + "/rollback"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				mgr, root := trustFixture(t)
				const stable = "stable.example.com"
				const rotate = "rotate.example.com"
				const added = "added.example.com"
				path := func(host string) string { return filepath.Join(root, caPath(host)) }
				oldCA, newCA := testCA(t, "old"), testCA(t, "new")
				current := registrySpec(t, endpoint{registry: stable, ca: oldCA}, endpoint{registry: rotate, ca: oldCA, password: "old"})
				first := registrySpec(t, endpoint{registry: stable, ca: oldCA}, endpoint{registry: rotate, ca: newCA, password: "new"}, endpoint{registry: added, ca: newCA})
				next := current
				if tc.operation == "commit" {
					next = first
				}
				require.NoError(t, syncError(mgr.Sync(ctx, current)))
				unchanged := statFile(t, path(stable))
				// A disk-only file at the new destination is replaced by preparation.
				require.NoError(t, os.MkdirAll(filepath.Dir(path(added)), 0o755))
				require.NoError(t, os.WriteFile(path(added), []byte("disk only"), 0o600))
				require.NoError(t, mgr.BeforeUpdate(ctx, current, first))
				assertSystemFile(t, path(added), newCA)
				staged, ok := mgr.StagedPath(live(processHome))
				require.True(t, ok)
				factory := fileio.NewReadWriterFactory(root)
				interrupted := errors.New("registry write interrupted")
				breaking := registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
					rw, err := factory(user)
					fail := func(run func() error) error {
						if tc.afterWrite {
							require.NoError(t, run())
						}
						return interrupted
					}
					return publicationReadWriter{ReadWriter: rw, replace: func(dir, name string, write func() error) error {
						p := filepath.Join(dir, name)
						if tc.operation == "restore" && p == caPath(rotate) || tc.operation == "commit" && p == live(processHome) {
							return fail(write)
						}
						return write()
					}, remove: func(dir, name string, unlink func() error) error {
						if tc.operation == "withdraw" && filepath.Join(dir, name) == caPath(added) {
							return fail(unlink)
						}
						return unlink()
					}}, err
				}, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				if tc.operation == "commit" {
					require.ErrorIs(t, syncError(breaking.Sync(ctx, next)), interrupted)
				} else {
					require.ErrorIs(t, breaking.BeforeUpdate(ctx, current, next), interrupted)
				}

				restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
				t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
				if rollback {
					next = current
				} else {
					require.NoError(t, restarted.BeforeUpdate(ctx, current, next))
				}
				require.NoError(t, syncError(restarted.Sync(ctx, next)))
				require.NoError(t, restarted.Cleanup())
				require.NoFileExists(t, staged)
				require.True(t, os.SameFile(unchanged, statFile(t, path(stable))))
				if next == first {
					assertSystemFile(t, path(added), newCA)
					assertSystemFile(t, path(rotate), newCA)
					assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{rotate: "test:new"})
				} else {
					require.NoFileExists(t, path(added))
					assertSystemFile(t, path(rotate), oldCA)
					assertAuth(t, filepath.Join(root, live(processHome)), map[string]string{rotate: "test:old"})
				}
			})
		}
	}
}

func TestRegistryHomeChangeAcrossRestartPreservesRenderedIdentity(t *testing.T) {
	mgr, root := fixture(t)
	factory := fileio.NewReadWriterFactory(root)
	ctx := t.Context()
	const newHome = "/var/local/new-workload"
	require.NoError(t, os.MkdirAll(filepath.Join(root, newHome), 0o700))
	user := v1beta1.Username("workload")
	intent := registrySpec(t, endpoint{registry: "registry.example.com", user: &user, password: "synthetic"})
	version := map[string]string{v1beta1.DeviceAnnotationRenderedVersion: "11"}
	desired := &v1beta1.Device{Metadata: v1beta1.ObjectMeta{Annotations: &version}, Spec: intent}
	before, err := json.Marshal(desired)
	require.NoError(t, err)
	require.NoError(t, syncError(mgr.Sync(ctx, intent)))
	assertAuth(t, filepath.Join(root, live(namedHome)), map[string]string{"registry.example.com": "test:synthetic"})

	start := func() registryconfig.Manager {
		return registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(func(name v1beta1.Username) (userutil.Account, error) {
			require.Equal(t, user, name)
			account, err := fixtureAccount(name)
			account.HomeDir = newHome
			return account, err
		}))
	}
	preparing := start()
	require.NoError(t, preparing.BeforeUpdate(ctx, intent, intent))
	oldStage, ok := preparing.StagedPath(live(newHome))
	require.True(t, ok)
	require.NoFileExists(t, filepath.Join(root, live(namedHome)))
	require.NoFileExists(t, filepath.Join(root, live(newHome)))
	restarted := start()
	require.NoError(t, restarted.BeforeUpdate(ctx, intent, intent))
	require.NoFileExists(t, oldStage)
	require.NoError(t, syncError(restarted.Sync(ctx, intent)))
	require.NoError(t, restarted.AfterUpdate(ctx, intent))
	require.NoFileExists(t, filepath.Join(root, live(namedHome)))
	assertAuth(t, filepath.Join(root, live(newHome)), map[string]string{"registry.example.com": "test:synthetic"})
	after, err := json.Marshal(desired)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, "11", desired.Version())
}

func TestRegistrySupersedesInterruptedAuthoredHandover(t *testing.T) {
	mgr, root := trustFixture(t)
	ctx := t.Context()
	const host = "handover.example.com"
	path := caPath(host)
	current := &v1beta1.DeviceSpec{}
	generated := registrySpec(t, endpoint{registry: host, ca: testCA(t, "provisional")})
	require.NoError(t, mgr.BeforeUpdate(ctx, current, generated))

	// The handler has yielded the destination, but ordinary config still has
	// to write the authored contents.
	authored := withAuthored(t, &v1beta1.DeviceSpec{}, v1beta1.FileSpec{Path: path, Content: "authored CA"})
	outputs, err := mgr.Sync(ctx, authored)
	require.NoError(t, err)
	require.Empty(t, outputs)
	require.FileExists(t, filepath.Join(root, path))

	restarted := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(fixtureAccount))
	require.NoError(t, restarted.BeforeUpdate(ctx, current, &v1beta1.DeviceSpec{}))
	require.NoFileExists(t, filepath.Join(root, path), "the interrupted handover must not strand a provisional CA")
}

func TestRegistryAuthoredHandoverAcrossRestartAndRollback(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		registrySynced, configSynced bool
	}{
		{name: "When the agent restarts after preparation it should adopt the protected output"},
		{name: "When the agent restarts before obsolete-file cleanup it should preserve the adopted output", registrySynced: true},
		{name: "When the agent restarts after obsolete-file cleanup it should preserve the adopted output", registrySynced: true, configSynced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, root := trustFixture(t)
			ctx := t.Context()
			const host = "handover.example.com"
			const unrelated = "/etc/registry-handover"
			path := caPath(host)
			authored := func(path, content string) v1beta1.FileSpec {
				return v1beta1.FileSpec{Path: path, Content: content, User: v1beta1.Username(strconv.Itoa(os.Geteuid())), Group: strconv.Itoa(os.Getegid())}
			}
			old := withAuthored(t, &v1beta1.DeviceSpec{}, authored(path, "authored CA"), authored(unrelated, "keep"))
			ca := testCA(t, "generated")
			next := withAuthored(t, registrySpec(t, endpoint{registry: host, ca: ca}), authored(unrelated, "keep"))
			factory := fileio.NewReadWriterFactory(root)
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			controller := config.NewController(rw, dataDir, log.NewPrefixLogger("handover"))
			require.NoError(t, controller.Sync(ctx, &v1beta1.DeviceSpec{}, old))
			require.NoError(t, mgr.BeforeUpdate(ctx, old, next))
			assertSystemFile(t, rw.PathFor(path), ca)
			prepared := statFile(t, rw.PathFor(path))
			if tc.registrySynced {
				outputs, err := mgr.Sync(ctx, next)
				require.NoError(t, err)
				if tc.configSynced {
					require.NoError(t, controller.Sync(ctx, old, next, config.WithHandlerOutputPaths(outputs)))
				}
			}
			restarted := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(fixtureAccount))
			require.NoError(t, restarted.BeforeUpdate(ctx, old, next))
			outputs, err := restarted.Sync(ctx, next)
			require.NoError(t, err)
			require.NoError(t, controller.Sync(ctx, old, next, config.WithHandlerOutputPaths(outputs)))
			require.True(t, os.SameFile(prepared, statFile(t, rw.PathFor(path))))
			outputs, err = restarted.Sync(ctx, old)
			require.NoError(t, err)
			require.NoError(t, controller.Sync(ctx, next, old, config.WithHandlerOutputPaths(outputs)))
			for path, want := range map[string]string{path: "authored CA", unrelated: "keep"} {
				got, err := rw.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
		})
	}
}
