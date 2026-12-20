//go:build linux

package phasebootstrap

import (
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestAcquisitionSocketAndWorkspaceFilter(t *testing.T) {
	const childEnv = "FLIGHTCTL_TEST_ACQUISITION_SECCOMP_CHILD"
	if os.Getenv(childEnv) != "1" {
		binary, err := os.Executable()
		require.NoError(t, err)
		// #nosec G204 -- this only re-executes the current test binary.
		command := exec.CommandContext(t.Context(), binary, "-test.run=^TestAcquisitionSocketAndWorkspaceFilter$")
		command.Env = append(os.Environ(), childEnv+"=1")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	// Keep the prctl and the seccomp install on the same OS thread.
	runtime.LockOSThread()
	require.NoError(t, unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	require.NoError(t, restrictAcquisitionSockets())
	tcp, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	require.NoError(t, err)
	require.NoError(t, unix.Close(tcp))
	_, err = unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	require.ErrorIs(t, err, unix.EPERM)
	_, err = unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.ErrorIs(t, err, unix.EPERM)
	// fsxattr modification must fail before the kernel inspects the fd.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, 0, 0x401c5820, 0)
	require.Equal(t, unix.EPERM, errno)
	_, _, errno = unix.Syscall6(unix.SYS_FILE_SETATTR, 0, 0, 0, 0, 0, 0)
	require.Equal(t, unix.EPERM, errno)
}
