package client

import (
	"context"
	"os/user"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
)

// TestCopyContainerDataUsesConfiguredPodmanUser creates clients through the
// production factory and redirects only their command execution to the fake
// podman, so the mount strategy is chosen from the application user exactly
// as on a device.
func TestCopyContainerDataUsesConfiguredPodmanUser(t *testing.T) {
	testCases := []struct {
		name          string
		username      v1beta1.Username
		rootless      bool
		expectedCalls []string
	}{
		{
			name:     "When the application user is not root it should mount, read and unmount in one unshare session",
			username: "nobody",
			rootless: true,
			expectedCalls: []string{
				"outside unshare sh -c ",
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
		},
		{
			name:     "When the application user is root it should mount and unmount without unshare",
			username: v1beta1.RootUsername,
			rootless: false,
			expectedCalls: []string{
				"outside image mount " + fakeImageID,
				"outside image unmount " + fakeImageID,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			if u, err := user.Lookup(tc.username.String()); err != nil {
				t.Skipf("requires user %s", tc.username)
			} else if tc.rootless {
				require.NotEqual("0", u.Uid)
			}
			f := setupFakePodman(t, tc.rootless, nil)

			// Ownership changes need privileges; the files written are not the
			// subject of this test.
			rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
			factory := NewPodmanFactory(log.NewPrefixLogger("test"), poll.Config{},
				func(v1beta1.Username) (fileio.ReadWriter, error) { return rw, nil })
			podman, err := factory(tc.username)
			require.NoError(err)
			podman.exec = f.exec

			dest := f.newDest(t, "dest")
			require.NoError(podman.CopyContainerData(context.Background(), fakeImageID, dest))
			requireExtractedImage(t, dest)
			requireCallPrefixes(t, f.calls(t), tc.expectedCalls)
			require.Zero(f.mounts(t))
		})
	}
}
