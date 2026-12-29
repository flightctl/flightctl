//go:build linux

package client

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
)

func TestWhenPodmanUsesAnApplicationUserItShouldSelectTheUsersMountMode(t *testing.T) {
	factory := NewPodmanFactory(log.NewPrefixLogger("test"), poll.Config{}, fileio.NewReadWriterFactory(t.TempDir()))
	for _, tc := range []struct {
		name     string
		username v1beta1.Username
		rootless bool
	}{
		{"When the user is omitted it should use the process identity", "", os.Geteuid() != 0},
		{"When the user is root it should use rootful mounting", v1beta1.RootUsername, false},
		{"When the user is unprivileged it should use rootless mounting", "nobody", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			podman, err := factory(tc.username)
			var account *user.User
			if !tc.username.IsCurrentProcessUser() {
				var lookupErr error
				account, lookupErr = user.Lookup(tc.username.String())
				if lookupErr != nil {
					t.Skipf("test account %q unavailable: %v", tc.username, lookupErr)
				}
			}
			require.NoError(t, err)
			require.Equal(t, tc.rootless, podman.rootless)
			credentials := podman.exec.CommandContext(t.Context(), podmanCmd).SysProcAttr.Credential
			if account == nil {
				require.Nil(t, credentials)
			} else {
				require.NotNil(t, credentials)
				require.Equal(t, account.Uid, strconv.FormatUint(uint64(credentials.Uid), 10))
			}
		})
	}
}

func TestWhenRootlessPodmanCopiesAnImageItShouldKeepTheMountInOneSession(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failMount   bool
		failCopy    bool
		failUnmount bool
		cancelCopy  bool
		wantError   string
		wantCalls   string
	}{
		{
			name:      "When the mount succeeds it should copy regular files and unmount",
			wantCalls: "unshare\nmount\nunmount\n",
		},
		{
			name:      "When the mount fails it should report the error",
			failMount: true,
			wantError: "mount failed",
			wantCalls: "unshare\nmount\n",
		},
		{
			name:      "When copying fails it should still unmount",
			failCopy:  true,
			wantError: "copying rootless image",
			wantCalls: "unshare\nmount\nunmount\n",
		},
		{
			name:        "When unmounting fails it should report the error",
			failUnmount: true,
			wantError:   "unmount failed",
			wantCalls:   "unshare\nmount\nunmount\n",
		},
		{
			name:       "When copying is canceled it should still unmount",
			cancelCopy: true,
			wantCalls:  "unshare\nmount\nunmount\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mountPoint := filepath.Join(root, "image mount")
			require.NoError(t, os.MkdirAll(filepath.Join(mountPoint, "nested dir", "empty"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(mountPoint, "nested dir", ".app.container"), []byte("[Container]\n"), 0o600))
			require.NoError(t, os.Symlink("nested dir/.app.container", filepath.Join(mountPoint, "link")))
			require.NoError(t, syscall.Mkfifo(filepath.Join(mountPoint, "fifo"), 0o600))
			t.Setenv("TEST_IMAGE_MOUNT", mountPoint)
			commands := filepath.Join(root, "commands")
			t.Setenv("TEST_IMAGE_COMMANDS", commands)
			if tc.failMount {
				t.Setenv("TEST_IMAGE_MOUNT_ERROR", "mount failed")
			}
			if tc.failUnmount {
				t.Setenv("TEST_IMAGE_UNMOUNT_ERROR", "unmount failed")
			}
			bin := t.TempDir()
			podmanPath := filepath.Join(bin, "podman")
			require.NoError(t, os.WriteFile(podmanPath, []byte(`#!/bin/sh
set -eu
if [ "$1" = unshare ]; then
    printf '%s\n' unshare >> "$TEST_IMAGE_COMMANDS"
    export TEST_IMAGE_NS=1
    shift
    "$@"
    exit
fi
[ "${TEST_IMAGE_NS:-}" = 1 ] || exit 125
[ "$1" = image ] && [ "$3" = -- ] && [ "$4" = bundle ] || exit 125
printf '%s\n' "$2" >> "$TEST_IMAGE_COMMANDS"
case "$2" in
    mount)
        if [ -n "${TEST_IMAGE_MOUNT_ERROR:-}" ]; then
            printf '%s\n' "$TEST_IMAGE_MOUNT_ERROR" >&2
            exit 125
        fi
        printf '%s\n' "$TEST_IMAGE_MOUNT"
        ;;
    unmount)
        if [ -n "${TEST_IMAGE_UNMOUNT_ERROR:-}" ]; then
            printf '%s\n' "$TEST_IMAGE_UNMOUNT_ERROR" >&2
            exit 125
        fi
        ;;
    *) exit 125 ;;
esac
`), 0o600))
			require.NoError(t, os.Chmod(podmanPath, 0o700))
			t.Setenv("PATH", strings.Join([]string{bin, os.Getenv("PATH")}, string(os.PathListSeparator)))
			rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
			const destination = "/application staging"
			require.NoError(t, rw.MkdirAll(destination, 0o700))
			if tc.failCopy {
				require.NoError(t, rw.WriteFile(destination+"/nested dir", nil, 0o600))
			}

			podman := NewPodman(log.NewPrefixLogger("test"), executer.NewCommonExecuter(), rw, poll.Config{}, WithPodmanRootless(true))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			if tc.cancelCopy {
				started := filepath.Join(root, "copy-started")
				t.Setenv("TEST_IMAGE_COPY_STARTED", started)
				findPath := filepath.Join(bin, "find")
				require.NoError(t, os.WriteFile(findPath, []byte(`#!/bin/sh
set -eu
: > "$TEST_IMAGE_COPY_STARTED"
exec sleep 60
`), 0o600))
				require.NoError(t, os.Chmod(findPath, 0o700))
				results := make(chan error, 1)
				go func() { results <- podman.CopyContainerData(ctx, "bundle", destination) }()
				require.Eventually(t, func() bool {
					_, err := os.Stat(started)
					return err == nil
				}, 5*time.Second, 10*time.Millisecond)
				cancel()
				select {
				case err = <-results:
				case <-time.After(5 * time.Second):
					t.Fatal("copy did not stop after cancellation")
				}
			} else {
				err = podman.CopyContainerData(ctx, "bundle", destination)
			}
			if tc.cancelCopy {
				require.ErrorIs(t, err, context.Canceled)
			} else if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				file := rw.PathFor(destination + "/nested dir/.app.container")
				require.FileExists(t, file)
				data, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, "[Container]\n", string(data))
				info, err := os.Stat(file)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
				info, err = os.Stat(rw.PathFor(destination))
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
				require.DirExists(t, rw.PathFor(destination+"/nested dir/empty"))
				require.NoFileExists(t, rw.PathFor(destination+"/link"))
				require.NoFileExists(t, rw.PathFor(destination+"/fifo"))
			}
			calls, err := os.ReadFile(commands)
			require.NoError(t, err)
			require.Equal(t, tc.wantCalls, string(calls))
		})
	}
}
