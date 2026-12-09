package fileio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestResolveTrustedPath(t *testing.T) {
	link := func(target, name string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700))
			require.NoError(t, os.Symlink(target, filepath.Join(root, name)))
		}
	}
	shared := func(t *testing.T, root string) {
		dir := filepath.Join(root, "shared")
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.Chmod(dir, 0o777))
		require.NoError(t, os.Symlink("../var/home", filepath.Join(dir, "alias")))
	}
	testCases := []struct {
		name  string
		setup func(*testing.T, string)
		path  string
		want  string
		err   error
	}{
		{name: "When the path has no links it should return it unchanged", path: "/var/home/alice", want: "/var/home/alice"},
		{name: "When a trusted directory holds a relative link it should follow it", setup: link("var/home", "home"), path: "/home/alice", want: "/var/home/alice"},
		{name: "When a link is absolute it should resolve inside the root", setup: link("/var/home", "home"), path: "/home/alice", want: "/var/home/alice"},
		{name: "When the final component is a link it should follow it", setup: link("var/home", "home"), path: "/home", want: "/var/home"},
		{name: "When a link climbs with dot-dot it should resolve against the link directory", setup: link("../home", "var/links/home"), path: "/var/links/home/alice", want: "/var/home/alice"},
		{name: "When links form a chain it should follow each one", setup: func(t *testing.T, root string) {
			link("b", "a")(t, root)
			link("var/home", "b")(t, root)
		}, path: "/a/alice", want: "/var/home/alice"},
		{name: "When the path climbs above the root it should stay at the root", path: "/../var/home", want: "/var/home"},
		{name: "When a component is missing it should keep the rest verbatim", setup: link("var/home", "home"), path: "/home/missing/../x", want: "/var/home/missing/../x"},
		{name: "When a component is a file it should stop there", setup: func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "var", "file"), nil, 0o600))
		}, path: "/var/file/x", want: "/var/file/x"},
		{name: "When a link sits in a directory others can write it should refuse it", setup: shared, path: "/shared/alias/alice", err: errors.ErrUnsafeFileType},
		{name: "When links loop it should fail", setup: link("loop", "loop"), path: "/loop/x", err: unix.ELOOP},
		{name: "When the path is relative it should fail", path: "var/home", err: errors.ErrInvalidPath},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			rw, root := newRootReader(t)
			require.NoError(os.MkdirAll(filepath.Join(root, "var", "home", "alice"), 0o700))
			if tc.setup != nil {
				tc.setup(t, root)
			}
			got, err := rw.ResolveTrustedPath(tc.path)
			if tc.err != nil {
				require.ErrorIs(err, tc.err)
				return
			}
			require.NoError(err)
			require.Equal(tc.want, got)
		})
	}
}
