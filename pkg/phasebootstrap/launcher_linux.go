//go:build linux

// Package phasebootstrap contains the small, statically linked trampoline used
// to prove a phase's namespaces immediately before it replaces itself with the
// updater executable.
package phasebootstrap

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Command is the private command-line marker understood by the launcher.
const Command = "--internal-phase-launcher"

// NamespaceID identifies one namespace by its procfs device and inode.
type NamespaceID struct {
	Device uint64
	Inode  uint64
}

// Identity records a process's PID, network, and IPC namespaces.
type Identity struct {
	PID     NamespaceID
	Network NamespaceID
	IPC     NamespaceID
}

// CurrentIdentity reads namespace identities for the calling process.
func CurrentIdentity() (Identity, error) {
	return identityAt("/proc/self/ns")
}

// InitIdentity reads the namespaces of PID 1, the system manager's namespace
// baseline for the supported host profile.
func InitIdentity() (Identity, error) {
	return identityAt("/proc/1/ns")
}

func identityAt(root string) (Identity, error) {
	var identity Identity
	for _, entry := range []struct {
		name   string
		target *NamespaceID
	}{
		{name: "pid", target: &identity.PID},
		{name: "net", target: &identity.Network},
		{name: "ipc", target: &identity.IPC},
	} {
		var stat syscall.Stat_t
		if err := syscall.Stat(root+"/"+entry.name, &stat); err != nil {
			return Identity{}, fmt.Errorf("inspect %s namespace: %w", entry.name, err)
		}
		entry.target.Device = stat.Dev
		entry.target.Inode = stat.Ino
		if entry.target.Inode == 0 {
			return Identity{}, fmt.Errorf("%s namespace has no identity", entry.name)
		}
	}
	return identity, nil
}

// Args returns the trampoline's fixed identity arguments.
func Args(identity Identity) []string {
	return []string{
		Command,
		strconv.FormatUint(identity.PID.Device, 10), strconv.FormatUint(identity.PID.Inode, 10),
		strconv.FormatUint(identity.Network.Device, 10), strconv.FormatUint(identity.Network.Inode, 10),
		strconv.FormatUint(identity.IPC.Device, 10), strconv.FormatUint(identity.IPC.Inode, 10),
	}
}

// AcquisitionArgs binds the launcher to the executor's prepared namespace.
func AcquisitionArgs(network NamespaceID) []string {
	return []string{"--acquisition-network", strconv.FormatUint(network.Device, 10), strconv.FormatUint(network.Inode, 10)}
}

// Run proves that all required namespaces differ from the host baseline, then
// replaces the launcher process with the updater while preserving its argv.
func Run(args []string) error {
	if len(args) < 9 || args[0] != Command {
		return errors.New("invalid phase launcher invocation")
	}
	if os.Geteuid() != 65534 || os.Getegid() != 65534 {
		return errors.New("phase launcher is not running as the restricted service user")
	}
	expected, err := parseIdentity(args[1:7])
	if err != nil {
		return err
	}
	actual, err := CurrentIdentity()
	if err != nil {
		return err
	}
	if err := ValidateIsolation(actual, expected); err != nil {
		return err
	}
	argv := args[7:]
	if len(argv) >= 5 && argv[0] == "--acquisition-network" {
		if err := validateAcquisition(actual.Network, argv[1], argv[2]); err != nil {
			return err
		}
		argv = argv[3:]
	}
	if len(argv) < 2 || argv[0] != "--" || argv[1] == "" || argv[1][0] != '/' {
		return errors.New("invalid phase launcher entrypoint")
	}
	argv = argv[1:]
	// #nosec G204 -- the executable comes from the verified manifest; the remaining arguments are agent-generated protocol arguments.
	if err := syscall.Exec(argv[0], argv, nil); err != nil {
		return fmt.Errorf("exec pinned phase entrypoint: %w", err)
	}
	return nil
}

func validateAcquisition(actual NamespaceID, device, inode string) error {
	dev, devErr := strconv.ParseUint(device, 10, 64)
	ino, inoErr := strconv.ParseUint(inode, 10, 64)
	if devErr != nil || inoErr != nil || ino == 0 || actual != (NamespaceID{Device: dev, Inode: ino}) {
		return errors.New("acquisition network namespace was not installed")
	}
	var fs unix.Statfs_t
	const required = unix.ST_NODEV | unix.ST_NOEXEC | unix.ST_NOSUID
	if err := unix.Statfs("/work", &fs); err != nil || fs.Type != 0x58465342 || fs.Flags&required != required || fs.Flags&unix.ST_RDONLY != 0 {
		return errors.New("acquisition workspace mount was not installed")
	}
	return restrictAcquisitionSockets()
}

func restrictAcquisitionSockets() error {
	// systemd has already restricted the process to the native syscall ABI.
	// seccomp_data places the syscall number at 0 and native 64-bit arguments
	// at 16, 24, and 32. The supported architectures are little endian.
	const loadWord = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const result = unix.BPF_RET | unix.BPF_K
	filter := [...]unix.SockFilter{
		{Code: loadWord, K: 0},
		// Filesystem ioctls could otherwise let a project directory's
		// owner alter XFS attributes or inheritance inside the workspace.
		{Code: equal, K: unix.SYS_IOCTL, Jt: 11},
		{Code: equal, K: unix.SYS_FILE_SETATTR, Jt: 10},
		{Code: equal, K: unix.SYS_SOCKET, Jf: 10},
		{Code: loadWord, K: 16},
		{Code: equal, K: unix.AF_INET, Jt: 1},
		{Code: equal, K: unix.AF_INET6, Jf: 6},
		{Code: loadWord, K: 24},
		{Code: unix.BPF_ALU | unix.BPF_AND | unix.BPF_K, K: ^uint32(unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK)},
		{Code: equal, K: unix.SOCK_STREAM, Jf: 3},
		{Code: loadWord, K: 32},
		{Code: equal, K: 0, Jt: 2},
		{Code: equal, K: unix.IPPROTO_TCP, Jt: 1},
		{Code: result, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		{Code: result, K: unix.SECCOMP_RET_ALLOW},
	}
	if nativeEndian := uint16(1); *(*byte)(unsafe.Pointer(&nativeEndian)) != 1 {
		return errors.New("acquisition socket filter requires a little-endian host")
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	resultCode, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	if errno != 0 || resultCode != 0 {
		return fmt.Errorf("install acquisition socket filter: %w", errno)
	}
	return nil
}

func parseIdentity(values []string) (Identity, error) {
	var identity Identity
	for i, target := range []*NamespaceID{&identity.PID, &identity.Network, &identity.IPC} {
		device, err := strconv.ParseUint(values[i*2], 10, 64)
		if err != nil {
			return Identity{}, errors.New("invalid phase launcher namespace identity")
		}
		inode, err := strconv.ParseUint(values[i*2+1], 10, 64)
		if err != nil || inode == 0 {
			return Identity{}, errors.New("invalid phase launcher namespace identity")
		}
		target.Device, target.Inode = device, inode
	}
	return identity, nil
}

// ValidateIsolation fails if the process shares any required host namespace.
func ValidateIsolation(actual, expected Identity) error {
	if actual.PID == expected.PID || actual.Network == expected.Network || actual.IPC == expected.IPC {
		return errors.New("required phase namespace isolation is not active")
	}
	return nil
}
