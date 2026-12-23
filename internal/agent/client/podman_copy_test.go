package client

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
)

const archiveCallPrefix = "outside unshare sh -c set -eu"

func newFakeClient(f *fakePodmanEnv, rootless bool, logger *log.PrefixLogger) *Podman {
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	return NewPodman(logger, f.exec, rw, poll.Config{}, WithRootless(rootless))
}

// addSpecialEntries adds inert entries that the rootless copy must not
// materialize or restore: an in-bundle relative alias, a FIFO and a regular
// file with special permission bits.
func addSpecialEntries(t *testing.T) {
	t.Helper()
	require := require.New(t)
	rootfs := os.Getenv("FAKE_PODMAN_ROOTFS")
	require.NoError(os.Symlink("compose.yaml", filepath.Join(rootfs, "app", "alias.yaml")))
	require.NoError(syscall.Mkfifo(filepath.Join(rootfs, "app", "pipe"), 0o600))
	tool := filepath.Join(rootfs, "app", "tool")
	require.NoError(os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700)) // #nosec G306 -- test fixture
	require.NoError(os.Chmod(tool, 0o755|os.ModeSetuid|os.ModeSticky))
}

// requireRegularOnly checks that only directories and regular files were
// extracted and that special permission bits were not restored.
func requireRegularOnly(t *testing.T, dest string) {
	t.Helper()
	require := require.New(t)
	requireExtractedImage(t, dest)
	for _, name := range []string{"alias.yaml", "pipe"} {
		_, err := os.Lstat(filepath.Join(dest, "app", name))
		require.True(os.IsNotExist(err), "%s must be omitted: %v", name, err)
	}
	info, err := os.Lstat(filepath.Join(dest, "app", "tool"))
	require.NoError(err)
	require.True(info.Mode().IsRegular())
	require.Equal(os.FileMode(0o755), info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
	err = filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		require.True(info.Mode().IsRegular() || info.IsDir(), "unexpected entry %s with mode %s", path, info.Mode())
		return nil
	})
	require.NoError(err)
}

func TestCopyContainerData(t *testing.T) {
	testCases := []struct {
		name            string
		rootless        bool
		special         bool
		env             map[string]string
		setupDest       func(t *testing.T, dest string)
		expectedError   string
		expectedLog     string
		expectedCalls   []string
		expectedMounts  int
		expectedCommand []string
		verify          func(t *testing.T, dest string)
	}{
		{
			name:     "When podman is rootless it should archive in one unshare session and extract only directories and regular files as the podman user",
			rootless: true,
			special:  true,
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
			expectedCommand: []string{
				"podman unshare sh -c " + rootlessImageArchiveScript + " sh " + fakeImageID,
				"tar --extract --file=- --no-same-owner --preserve-permissions --no-overwrite-dir --directory=",
			},
			verify: requireRegularOnly,
		},
		{
			name:     "When podman is rootful it should mount and unmount without unshare",
			rootless: false,
			expectedCalls: []string{
				"outside image mount " + fakeImageID,
				"outside image unmount " + fakeImageID,
			},
			verify: requireExtractedImage,
		},
		{
			name:          "When the rootless mount fails it should return the podman error without unmounting",
			rootless:      true,
			env:           map[string]string{"FAKE_PODMAN_MOUNT_FAIL": "1"},
			expectedError: "mount failed",
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
			},
		},
		{
			name:     "When rootless extraction fails part way it should report it and unmount inside the session",
			rootless: true,
			setupDest: func(t *testing.T, dest string) {
				// A non-empty directory where the image has a file.
				require.NoError(t, os.MkdirAll(filepath.Join(dest, "app", "compose.yaml", "keep"), 0o755))
			},
			expectedError: "failed to copy rootless image " + fakeImageID + ": extract: ",
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
		},
		{
			name:          "When the extractor exits without reading it should report it and unmount inside the session",
			rootless:      true,
			env:           map[string]string{"FAKE_TAR_EXTRACT_FAIL": "1"},
			expectedError: "extraction refused",
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
		},
		{
			name:          "When the session's archive is cut short it should fail rather than accept partial contents",
			rootless:      true,
			env:           map[string]string{"FAKE_TAR_TRUNCATE": "1"},
			expectedError: "filter: reading image archive: unexpected EOF",
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
		},
		{
			name:           "When the rootless unmount fails it should keep the extracted contents and log the failure",
			rootless:       true,
			env:            map[string]string{"FAKE_PODMAN_UNMOUNT_FAIL": "1"},
			expectedLog:    "failed to unmount image: " + fakeImageID + " Error: unmount failed",
			expectedMounts: 1,
			expectedCalls: []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			},
			verify: requireExtractedImage,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := setupFakePodman(t, tc.rootless, tc.env)
			if tc.special {
				addSpecialEntries(t)
			}
			var logs bytes.Buffer
			logger := log.NewPrefixLogger("test")
			logger.SetOutput(&logs)
			podman := newFakeClient(f, tc.rootless, logger)
			dest := f.newDest(t, "dest")
			if tc.setupDest != nil {
				tc.setupDest(t, dest)
			}

			err := podman.CopyContainerData(context.Background(), fakeImageID, dest)
			if tc.expectedError != "" {
				require.ErrorContains(err, tc.expectedError)
				require.NotContains(err.Error(), "context canceled")
			} else {
				require.NoError(err)
			}
			if tc.expectedLog != "" {
				require.Contains(logs.String(), tc.expectedLog)
			}
			requireCallPrefixes(t, f.calls(t), tc.expectedCalls)
			require.Equal(tc.expectedMounts, f.mounts(t))
			if tc.expectedCommand != nil {
				// Both commands are built by the client's executer, which
				// carries the configured podman user.
				recorded := f.exec.recorded()
				requireCallPrefixes(t, recorded, tc.expectedCommand)
				require.True(strings.HasSuffix(recorded[1], "--directory="+dest), "extract command: %q", recorded[1])
			}
			if tc.verify != nil {
				tc.verify(t, dest)
			}

			if tc.expectedError != "" {
				// Cleanup leaves the client usable for the next extraction.
				for k := range tc.env {
					t.Setenv(k, "")
				}
				next := f.newDest(t, "next")
				require.NoError(podman.CopyContainerData(context.Background(), fakeImageID, next))
				requireExtractedImage(t, next)
				require.Zero(f.mounts(t))
			}
		})
	}
}

func TestCopyContainerDataLifecycle(t *testing.T) {
	testCases := []struct {
		name          string
		cancelBefore  bool
		cancelAfter   time.Duration
		timeout       time.Duration
		mountDelay    string
		expectedError error
		expectedText  string
		maxDuration   time.Duration
	}{
		{
			name:          "When the context is canceled before the copy it should not run podman",
			cancelBefore:  true,
			mountDelay:    "1",
			expectedError: context.Canceled,
			maxDuration:   time.Second,
		},
		{
			name:          "When the context is canceled during the copy it should stop and unmount inside the session",
			cancelAfter:   200 * time.Millisecond,
			mountDelay:    "1",
			expectedError: context.Canceled,
			maxDuration:   5 * time.Second,
		},
		{
			name:          "When the archive stalls past the podman timeout it should return within the wait delay and unmount later",
			timeout:       200 * time.Millisecond,
			mountDelay:    "2",
			expectedError: context.DeadlineExceeded,
			expectedText:  "timed out after 200ms",
			maxDuration:   1500 * time.Millisecond,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			previousDelay := rootlessArchiveWaitDelay
			rootlessArchiveWaitDelay = 300 * time.Millisecond
			defer func() { rootlessArchiveWaitDelay = previousDelay }()

			f := setupFakePodman(t, true, map[string]string{"FAKE_PODMAN_MOUNT_DELAY": tc.mountDelay})
			podman := newFakeClient(f, true, log.NewPrefixLogger("test"))
			if tc.timeout > 0 {
				podman.timeout = tc.timeout
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelBefore {
				cancel()
			} else if tc.cancelAfter > 0 {
				timer := time.AfterFunc(tc.cancelAfter, cancel)
				defer timer.Stop()
			}

			start := time.Now()
			err := podman.CopyContainerData(ctx, fakeImageID, f.newDest(t, "dest"))
			elapsed := time.Since(start)
			require.ErrorIs(err, tc.expectedError)
			if tc.expectedText != "" {
				require.ErrorContains(err, tc.expectedText)
			}
			require.Less(elapsed, tc.maxDuration)

			if tc.cancelBefore {
				require.Empty(f.calls(t), "podman must not run after cancellation")
				return
			}
			// The session unmounts once its archive can no longer be written.
			require.Eventually(func() bool {
				return len(f.calls(t)) == 3 && f.mounts(t) == 0
			}, 10*time.Second, 50*time.Millisecond, "calls: %q", f.calls(t))
			requireCallPrefixes(t, f.calls(t), []string{
				archiveCallPrefix,
				"inside image mount " + fakeImageID,
				"inside image unmount " + fakeImageID,
			})

			// The client remains usable after the interrupted copy.
			t.Setenv("FAKE_PODMAN_MOUNT_DELAY", "")
			podman.timeout = defaultPodmanTimeout
			next := f.newDest(t, "next")
			require.NoError(podman.CopyContainerData(context.Background(), fakeImageID, next))
			requireExtractedImage(t, next)
			require.Zero(f.mounts(t))
		})
	}
}

// TestCopyContainerDataDestinationLinks checks that links already present in
// the destination are replaced rather than followed, and that links carried
// by the image are omitted.
func TestCopyContainerDataDestinationLinks(t *testing.T) {
	require := require.New(t)
	f := setupFakePodman(t, true, nil)
	rootfs := os.Getenv("FAKE_PODMAN_ROOTFS")
	require.NoError(os.Symlink("../../outside/sentinel", filepath.Join(rootfs, "app", "image-link")))

	outside := filepath.Join(f.tmp, "outside")
	require.NoError(os.MkdirAll(outside, 0o755))
	sentinel := filepath.Join(outside, "sentinel")
	require.NoError(os.WriteFile(sentinel, []byte("unchanged"), 0o600))

	dest := f.newDest(t, "dest")
	require.NoError(os.MkdirAll(filepath.Join(dest, "app"), 0o755))
	// Pre-existing links named like an image file and an image directory.
	require.NoError(os.Symlink(sentinel, filepath.Join(dest, "app", "compose.yaml")))
	require.NoError(os.Symlink(outside, filepath.Join(dest, "app", "nested")))

	podman := newFakeClient(f, true, log.NewPrefixLogger("test"))
	require.NoError(podman.CopyContainerData(context.Background(), fakeImageID, dest))

	data, err := os.ReadFile(sentinel)
	require.NoError(err)
	require.Equal("unchanged", string(data))
	entries, err := os.ReadDir(outside)
	require.NoError(err)
	require.Len(entries, 1, "nothing may be written outside the destination")

	for _, rel := range []string{"app/compose.yaml", "app/nested"} {
		info, err := os.Lstat(filepath.Join(dest, rel))
		require.NoError(err)
		require.Zero(info.Mode()&os.ModeSymlink, "%s must be replaced, not followed", rel)
	}
	requireExtractedImage(t, dest)
	_, err = os.Lstat(filepath.Join(dest, "app", "image-link"))
	require.True(os.IsNotExist(err), "image symlinks must be omitted: %v", err)
}

func TestPodmanFactoryRootlessIdentity(t *testing.T) {
	testCases := []struct {
		name     string
		username v1beta1.Username
		expected func(t *testing.T) bool
	}{
		{
			name:     "When the application user is root it should use rootful podman",
			username: v1beta1.RootUsername,
			expected: func(*testing.T) bool { return false },
		},
		{
			name:     "When the application user is not root it should use rootless podman regardless of the agent user",
			username: "nobody",
			expected: func(t *testing.T) bool {
				u, err := user.Lookup("nobody")
				if err != nil {
					t.Skip("requires a nobody user")
				}
				require.NotEqual(t, "0", u.Uid)
				return true
			},
		},
		{
			name:     "When the application runs as the agent user it should follow the agent identity",
			username: v1beta1.CurrentProcessUsername,
			expected: func(*testing.T) bool { return os.Geteuid() != 0 },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			expected := tc.expected(t)
			factory := NewPodmanFactory(log.NewPrefixLogger("test"), poll.Config{}, fileio.NewReadWriterFactory(t.TempDir()))
			podman, err := factory(tc.username)
			require.NoError(err)
			require.Equal(expected, podman.rootless)
		})
	}
}

// TestPodmanFactoryCommandsRunAsApplicationUser checks that commands built by
// a per-user client, such as the rootless extractor, carry that user's
// credentials rather than the agent's.
func TestPodmanFactoryCommandsRunAsApplicationUser(t *testing.T) {
	require := require.New(t)
	u, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("requires a nobody user")
	}
	factory := NewPodmanFactory(log.NewPrefixLogger("test"), poll.Config{}, fileio.NewReadWriterFactory(t.TempDir()))
	podman, err := factory("nobody")
	require.NoError(err)

	cmd := podman.exec.CommandContext(context.Background(), "tar", "--extract")
	require.NotNil(cmd.SysProcAttr)
	require.NotNil(cmd.SysProcAttr.Credential)
	require.Equal(u.Uid, strconv.FormatUint(uint64(cmd.SysProcAttr.Credential.Uid), 10))
	require.Equal(u.Gid, strconv.FormatUint(uint64(cmd.SysProcAttr.Credential.Gid), 10))
}

func TestFilterImageArchive(t *testing.T) {
	type entry struct {
		header tar.Header
		body   string
	}
	type kept struct {
		name     string
		typeflag byte
		mode     int64
		body     string
		linkname string
	}
	testCases := []struct {
		name          string
		entries       []entry
		truncate      int
		expectedError string
		expected      []kept
	}{
		{
			name: "When an archive has links and special files it should keep only directories, regular files and their hard links",
			entries: []entry{
				{header: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
				{header: tar.Header{Name: "./app/", Typeflag: tar.TypeDir, Mode: 0o2775, Uid: 7, Gid: 7}},
				{header: tar.Header{Name: "./app/compose.yaml", Typeflag: tar.TypeReg, Mode: 0o640, Size: 5, Uname: "app"}, body: "hello"},
				{header: tar.Header{Name: "./app/tool", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 2}, body: "ok"},
				{header: tar.Header{Name: "./app/same.yaml", Typeflag: tar.TypeLink, Linkname: "./app/compose.yaml"}},
				{header: tar.Header{Name: "./app/alias.yaml", Typeflag: tar.TypeSymlink, Linkname: "compose.yaml"}},
				{header: tar.Header{Name: "./app/alias-link", Typeflag: tar.TypeLink, Linkname: "./app/alias.yaml"}},
				{header: tar.Header{Name: "./app/pipe", Typeflag: tar.TypeFifo, Mode: 0o600}},
				{header: tar.Header{Name: "./app/dev", Typeflag: tar.TypeChar, Mode: 0o600, Devmajor: 1, Devminor: 3}},
			},
			expected: []kept{
				{name: "app/", typeflag: tar.TypeDir, mode: 0o775},
				{name: "app/compose.yaml", typeflag: tar.TypeReg, mode: 0o640, body: "hello"},
				{name: "app/tool", typeflag: tar.TypeReg, mode: 0o755, body: "ok"},
				{name: "app/same.yaml", typeflag: tar.TypeLink, linkname: "app/compose.yaml"},
			},
		},
		{
			name: "When an entry escapes the archive root it should fail",
			entries: []entry{
				{header: tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, body: "x"},
			},
			expectedError: "invalid path in image archive",
		},
		{
			name: "When an entry is absolute it should fail",
			entries: []entry{
				{header: tar.Header{Name: "/etc/app.conf", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, body: "x"},
			},
			expectedError: "invalid path in image archive",
		},
		{
			name: "When the archive is truncated inside a file it should fail",
			entries: []entry{
				{header: tar.Header{Name: "big", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4096}, body: strings.Repeat("x", 4096)},
			},
			truncate:      512 + 1000,
			expectedError: "reading image archive: unexpected EOF",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			var in bytes.Buffer
			tw := tar.NewWriter(&in)
			for _, e := range tc.entries {
				hdr := e.header
				require.NoError(tw.WriteHeader(&hdr))
				if e.body != "" {
					_, err := tw.Write([]byte(e.body))
					require.NoError(err)
				}
			}
			require.NoError(tw.Close())
			data := in.Bytes()
			if tc.truncate > 0 {
				data = data[:tc.truncate]
			}

			var out bytes.Buffer
			err := filterImageArchive(log.NewPrefixLogger("test"), bytes.NewReader(data), &out)
			if tc.expectedError != "" {
				require.ErrorContains(err, tc.expectedError)
				return
			}
			require.NoError(err)

			tr := tar.NewReader(&out)
			var got []kept
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(err)
				body, err := io.ReadAll(tr)
				require.NoError(err)
				require.Zero(hdr.Uid)
				require.Zero(hdr.Gid)
				require.Empty(hdr.Uname)
				got = append(got, kept{name: hdr.Name, typeflag: hdr.Typeflag, mode: hdr.Mode, body: string(body), linkname: hdr.Linkname})
			}
			require.Equal(tc.expected, got)
		})
	}
}
