package registryconfig_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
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
				require.NoFileExists(t, path(dropHost))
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

func TestRegistryPreparationDoesNotResolveCommittedAccounts(t *testing.T) {
	base, root := trustFixture(t)
	ctx := t.Context()
	const host = "committed.example.com"
	ca := testCA(t, "committed")
	current := registrySpec(t, endpoint{registry: host, ca: ca, password: "synthetic"})
	require.NoError(t, syncError(base.Sync(ctx, current)))
	mgr := registryconfig.NewManager(fileio.NewReadWriterFactory(root), dataDir, registryconfig.WithAccountLookup(func(v1beta1.Username) (userutil.Account, error) {
		return userutil.Account{}, errors.New("committed account is unavailable")
	}))
	require.NoError(t, mgr.BeforeUpdate(ctx, current, &v1beta1.DeviceSpec{}))
	assertSystemFile(t, filepath.Join(root, caPath(host)), ca)
}
