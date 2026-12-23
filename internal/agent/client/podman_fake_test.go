package client

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/stretchr/testify/require"
)

// fakePodmanScript models the namespace behavior relevant to image mounts.
// With FAKE_PODMAN_ROOTLESS set, "image mount" fails outside "podman unshare"
// and a mount made inside a session disappears when that session ends, as a
// rootless overlay mount does when its mount namespace is released. The mount
// count file tracks mounts that were never unmounted.
const fakePodmanScript = `#!/bin/sh
where=outside
if [ -n "${FAKE_PODMAN_SESSION:-}" ]; then where=inside; fi
printf '%s %s\n' "$where" "$(printf '%s' "$*" | tr '\n' ' ')" >> "$FAKE_PODMAN_LOG"
count() { n=$(cat "$FAKE_PODMAN_COUNT" 2>/dev/null || echo 0); echo $((n + $1)) > "$FAKE_PODMAN_COUNT"; }
case "$1" in
unshare)
	shift
	FAKE_PODMAN_SESSION=1 "$@"
	rc=$?
	if [ -n "${FAKE_PODMAN_ROOTLESS:-}" ]; then rm -rf "$FAKE_PODMAN_MOUNT"; fi
	exit $rc
	;;
image)
	case "$2" in
	mount)
		if [ "$3" != "$FAKE_PODMAN_IMAGE" ]; then echo "Error: $3: image not known" >&2; exit 125; fi
		if [ -n "${FAKE_PODMAN_MOUNT_FAIL:-}" ]; then echo "Error: mount failed" >&2; exit 125; fi
		if [ -n "${FAKE_PODMAN_ROOTLESS:-}" ] && [ "$where" = outside ]; then
			echo "Error: cannot run command \"podman image mount\" in rootless mode, must execute 'podman unshare' first" >&2
			exit 125
		fi
		if [ -n "${FAKE_PODMAN_MOUNT_DELAY:-}" ]; then sleep "$FAKE_PODMAN_MOUNT_DELAY"; fi
		rm -rf "$FAKE_PODMAN_MOUNT"
		cp -a "$FAKE_PODMAN_ROOTFS" "$FAKE_PODMAN_MOUNT"
		count 1
		echo "$FAKE_PODMAN_MOUNT"
		;;
	unmount)
		if [ -n "${FAKE_PODMAN_UNMOUNT_FAIL:-}" ]; then echo "Error: unmount failed" >&2; exit 125; fi
		rm -rf "$FAKE_PODMAN_MOUNT"
		count -1
		echo "$3"
		;;
	esac
	;;
*)
	echo "Error: unexpected command $*" >&2
	exit 125
	;;
esac
`

// fakeTarScript runs the real tar unless FAKE_TAR_EXTRACT_FAIL is set, in which
// case extraction fails before reading its input, or FAKE_TAR_TRUNCATE is set,
// in which case archive creation succeeds with output cut short.
const fakeTarScript = `#!/bin/sh
for arg in "$@"; do
	if [ "$arg" = "--extract" ] && [ -n "${FAKE_TAR_EXTRACT_FAIL:-}" ]; then echo "tar: extraction refused" >&2; exit 2; fi
	if [ "$arg" = "-cf" ] && [ -n "${FAKE_TAR_TRUNCATE:-}" ]; then "$FAKE_REAL_TAR" "$@" | head -c 1000; exit 0; fi
done
exec "$FAKE_REAL_TAR" "$@"
`

const fakeImageID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// recordingExecuter records the commands built through CommandContext.
type recordingExecuter struct {
	executer.Executer
	mu       sync.Mutex
	commands []string
}

func (r *recordingExecuter) CommandContext(ctx context.Context, command string, args ...string) *exec.Cmd {
	r.mu.Lock()
	r.commands = append(r.commands, strings.Join(append([]string{command}, args...), " "))
	r.mu.Unlock()
	return r.Executer.CommandContext(ctx, command, args...)
}

func (r *recordingExecuter) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.commands...)
}

type fakePodmanEnv struct {
	logPath   string
	countPath string
	tmp       string
	exec      *recordingExecuter
}

// calls returns the logged podman invocations.
func (f *fakePodmanEnv) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// mounts returns the number of image mounts that were not unmounted.
func (f *fakePodmanEnv) mounts(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(f.countPath)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return n
}

func (f *fakePodmanEnv) newDest(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(f.tmp, name)
}

func setupFakePodman(t *testing.T, rootless bool, env map[string]string) *fakePodmanEnv {
	t.Helper()
	require := require.New(t)
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires /bin/sh")
	}
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("requires tar")
	}

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	require.NoError(os.MkdirAll(binDir, 0o755))
	require.NoError(os.WriteFile(filepath.Join(binDir, "podman"), []byte(fakePodmanScript), 0o755)) // #nosec G306 -- test executable
	require.NoError(os.WriteFile(filepath.Join(binDir, "tar"), []byte(fakeTarScript), 0o755))       // #nosec G306 -- test executable

	// Image root filesystem with nested content, modes and a hard link.
	rootfs := filepath.Join(tmp, "rootfs")
	require.NoError(os.MkdirAll(filepath.Join(rootfs, "app", "nested"), 0o755))
	require.NoError(os.WriteFile(filepath.Join(rootfs, "app", "compose.yaml"), []byte("services: {}\n"), 0o640))   // #nosec G306 -- test fixture mode
	require.NoError(os.WriteFile(filepath.Join(rootfs, "app", "nested", "hook.sh"), []byte("#!/bin/sh\n"), 0o755)) // #nosec G306 -- test fixture
	require.NoError(os.Link(filepath.Join(rootfs, "app", "compose.yaml"), filepath.Join(rootfs, "app", "nested", "linked.yaml")))

	f := &fakePodmanEnv{
		logPath:   filepath.Join(tmp, "podman.log"),
		countPath: filepath.Join(tmp, "mounts"),
		tmp:       tmp,
		exec:      &recordingExecuter{Executer: executer.NewCommonExecuter()},
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_REAL_TAR", realTar)
	t.Setenv("FAKE_PODMAN_LOG", f.logPath)
	t.Setenv("FAKE_PODMAN_COUNT", f.countPath)
	t.Setenv("FAKE_PODMAN_ROOTFS", rootfs)
	t.Setenv("FAKE_PODMAN_MOUNT", filepath.Join(tmp, "mnt"))
	t.Setenv("FAKE_PODMAN_IMAGE", fakeImageID)
	for _, name := range []string{"FAKE_PODMAN_SESSION", "FAKE_PODMAN_ROOTLESS", "FAKE_PODMAN_MOUNT_FAIL",
		"FAKE_PODMAN_MOUNT_DELAY", "FAKE_PODMAN_UNMOUNT_FAIL", "FAKE_TAR_EXTRACT_FAIL", "FAKE_TAR_TRUNCATE"} {
		t.Setenv(name, "")
	}
	if rootless {
		t.Setenv("FAKE_PODMAN_ROOTLESS", "1")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	return f
}

func requireExtractedImage(t *testing.T, dest string) {
	t.Helper()
	require := require.New(t)

	data, err := os.ReadFile(filepath.Join(dest, "app", "compose.yaml"))
	require.NoError(err)
	require.Equal("services: {}\n", string(data))
	info, err := os.Stat(filepath.Join(dest, "app", "compose.yaml"))
	require.NoError(err)
	require.Equal(os.FileMode(0o640), info.Mode().Perm())

	info, err = os.Stat(filepath.Join(dest, "app", "nested", "hook.sh"))
	require.NoError(err)
	require.Equal(os.FileMode(0o755), info.Mode().Perm())

	data, err = os.ReadFile(filepath.Join(dest, "app", "nested", "linked.yaml"))
	require.NoError(err)
	require.Equal("services: {}\n", string(data))
}

func requireCallPrefixes(t *testing.T, calls, want []string) {
	t.Helper()
	require.Len(t, calls, len(want), "calls: %q", calls)
	for i := range want {
		require.True(t, strings.HasPrefix(calls[i], want[i]), "call %d: got %q, want prefix %q", i, calls[i], want[i])
	}
}
