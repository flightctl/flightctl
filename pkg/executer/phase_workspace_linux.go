//go:build linux

package executer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	xfsMagic           = 0x58465342
	xfsGetProjectAttrs = 0x801c581f // FS_IOC_FSGETXATTR
	xfsSetProjectAttrs = 0x401c5820 // FS_IOC_FSSETXATTR
	xfsProjectInherit  = 0x00000200
	xfsProjectQuota    = 2
	xfsGetQuota        = 0x5803
	xfsSetQuota        = 0x5804
	xfsGetQuotaStatus  = 0x5808
	xfsProjectEnforced = 1<<4 | 1<<5
)

// These structures mirror the fixed-width Linux XFS quota and ioctl ABI.
type xfsAttributes struct {
	Flags, ExtentSize, Extents, Project, CowExtentSize uint32
	_                                                  [8]byte
}

type xfsQuota struct {
	Version, Flags         uint8
	Fields                 uint16
	Project                uint32
	BlockHard, BlockSoft   uint64
	InodeHard, InodeSoft   uint64
	UsedBlocks, UsedInodes uint64
	_                      [56]byte
}

type xfsQuotaStatus struct {
	Version uint8
	_       uint8
	Flags   uint16
	_       [156]byte
}

func acquisitionQuota(project uint32, scratch int64, pageSize int) xfsQuota {
	return xfsQuota{Version: 1, Flags: xfsProjectQuota, Fields: 0xf, Project: project,
		BlockHard: uint64(scratch / 512), InodeHard: uint64(scratch / int64(pageSize))}
}

func xfsQuotactl(fd int, command, project uint32, arg unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(fd), uintptr(command<<8|xfsProjectQuota), uintptr(project), uintptr(arg), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func xfsAttributesIO(fd int, command uintptr, attr *xfsAttributes) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), command, uintptr(unsafe.Pointer(attr)))
	if errno != 0 {
		return errno
	}
	return nil
}

// CheckAcquisitionWorkspace verifies the configured storage before preparing any updater work.
func CheckAcquisitionWorkspace(root string) error {
	fd, err := openAcquisitionWorkspaceRoot(root)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

func openAcquisitionWorkspaceRoot(root string) (int, error) {
	if root == "" || root == "/" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return -1, fmt.Errorf("%w: an explicit acquisition workspace root is required", ErrPhaseUnsupported)
	}
	if err := validatePhaseRoot(root); err != nil {
		return -1, errors.Join(ErrPhaseUnsupported, err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, errors.Join(ErrPhaseUnsupported, err)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return -1, errors.Join(ErrPhaseUnsupported, err, unix.Close(fd))
	}
	const flags = unix.ST_NODEV | unix.ST_NOEXEC | unix.ST_NOSUID
	if fs.Type != xfsMagic || fs.Flags&flags != flags || !hasProjectQuotaEnforcement(fd) {
		return -1, errors.Join(fmt.Errorf("%w: acquisition requires XFS project quotas with nodev, nosuid and noexec", ErrPhaseUnsupported), unix.Close(fd))
	}
	var attrs xfsAttributes
	if err := xfsAttributesIO(fd, xfsGetProjectAttrs, &attrs); err != nil || attrs.Project != 0 || attrs.Flags&xfsProjectInherit != 0 {
		return -1, errors.Join(fmt.Errorf("%w: acquisition root must allow independent attempt quota projects", ErrPhaseUnsupported), unix.Close(fd))
	}
	return fd, nil
}

func hasProjectQuotaEnforcement(fd int) bool {
	quota := xfsQuotaStatus{Version: 1}
	return xfsQuotactl(fd, xfsGetQuotaStatus, 0, unsafe.Pointer(&quota)) == nil &&
		quota.Version == 1 && quota.Flags&xfsProjectEnforced == xfsProjectEnforced
}

func provisionAcquisitionWorkspace(root, attempt string, scratch int64) (string, error) {
	rootFD, err := openAcquisitionWorkspaceRoot(root)
	if err != nil {
		return "", err
	}
	// Directory handles used only for path and quota operations; the workspace is
	// made durable by explicit syncs, so close errors carry no extra signal.
	defer unix.Close(rootFD)
	if err := unix.Flock(rootFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return "", fmt.Errorf("lock acquisition workspace: %w", err)
	}
	name := acquisitionWorkspaceName(attempt)
	dirFD, err := mkdirOpenWorkspace(rootFD, name)
	if err != nil {
		return "", err
	}
	defer unix.Close(dirFD)
	if err := checkWorkspaceOwner(dirFD, 0); err != nil {
		return "", err
	}
	workFD, err := mkdirOpenWorkspace(dirFD, "work")
	if err != nil {
		return "", err
	}
	defer unix.Close(workFD)
	if err := configureWorkspaceQuota(rootFD, workFD, scratch); err != nil {
		return "", errors.Join(ErrPhaseUnsupported, err)
	}
	return filepath.Join(root, name, "work"), nil
}

func acquisitionWorkspaceName(attempt string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(attempt)))
}

// RetireAcquisitionWorkspace removes a workspace after its caller proves the
// attempt has no active or unresolved invocation.
func RetireAcquisitionWorkspace(root, attempt string) error {
	rootFD, err := openAcquisitionWorkspaceRoot(root)
	if err != nil {
		return err
	}
	defer unix.Close(rootFD)
	if err := unix.Flock(rootFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	name := acquisitionWorkspaceName(attempt)
	attemptFD, err := unix.Openat(rootFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return unix.Fsync(rootFD)
	}
	if err != nil {
		return err
	}
	// Read-only directory descriptor; removal durability is proven by the
	// explicit fsync below.
	defer unix.Close(attemptFD)
	if err := checkWorkspaceOwner(attemptFD, 0); err != nil {
		return err
	}
	if err := removeAcquisitionProject(root, name, rootFD, attemptFD); err != nil {
		return err
	}
	if err := unix.Unlinkat(rootFD, name, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return unix.Fsync(rootFD)
}

func removeAcquisitionProject(root, name string, rootFD, attemptFD int) error {
	workFD, err := unix.Openat(attemptFD, "work", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(workFD)
	var attrs xfsAttributes
	if err := xfsAttributesIO(workFD, xfsGetProjectAttrs, &attrs); err != nil {
		return err
	}
	if attrs.Project != 0 {
		// The root-owned, inaccessible attempt parent prevents new writes
		// between clearing the project's quota and removing the tree.
		quota := acquisitionQuota(attrs.Project, 0, os.Getpagesize())
		if err := xfsQuotactl(rootFD, xfsSetQuota, attrs.Project, unsafe.Pointer(&quota)); err != nil {
			return err
		}
	}
	return os.RemoveAll(filepath.Join(root, name, "work"))
}

func mkdirOpenWorkspace(parent int, name string) (int, error) {
	if err := unix.Mkdirat(parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, err
	}
	return unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func checkWorkspaceOwner(fd int, owner uint32) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return err
	}
	if info.Uid != owner || info.Mode&0o777 != 0o700 {
		return errors.New("untrusted acquisition workspace ownership or permissions")
	}
	return nil
}

func configureWorkspaceQuota(rootFD, workFD int, scratch int64) error {
	var attr xfsAttributes
	if err := xfsAttributesIO(workFD, xfsGetProjectAttrs, &attr); err != nil {
		return err
	}
	if attr.Project == 0 {
		if err := checkWorkspaceOwner(workFD, 0); err != nil {
			return err
		}
		project, err := allocateWorkspaceProject(rootFD)
		if err != nil {
			return err
		}
		quota := acquisitionQuota(project, scratch, os.Getpagesize())
		if err := xfsQuotactl(rootFD, xfsSetQuota, project, unsafe.Pointer(&quota)); err != nil {
			return err
		}
		attr.Project, attr.Flags = project, attr.Flags|xfsProjectInherit
		if err := xfsAttributesIO(workFD, xfsSetProjectAttrs, &attr); err != nil {
			return err
		}
	}
	if err := verifyWorkspaceQuota(workFD, scratch); err != nil {
		return err
	}
	return unix.Fchown(workFD, 65534, 65534)
}

func allocateWorkspaceProject(fd int) (uint32, error) {
	for range 32 {
		var seed [4]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return 0, err
		}
		project := binary.LittleEndian.Uint32(seed[:])&0x7fffffff | 1
		var quota xfsQuota
		err := xfsQuotactl(fd, xfsGetQuota, project, unsafe.Pointer(&quota))
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) {
			return project, nil
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, errors.New("could not allocate a unique acquisition quota project")
}

func verifyWorkspaceQuota(fd int, scratch int64) error {
	var attr xfsAttributes
	if err := xfsAttributesIO(fd, xfsGetProjectAttrs, &attr); err != nil {
		return err
	}
	if attr.Project == 0 || attr.Flags&xfsProjectInherit == 0 || !hasProjectQuotaEnforcement(fd) {
		return errors.New("acquisition workspace lacks inherited project quota enforcement")
	}
	var got xfsQuota
	if err := xfsQuotactl(fd, xfsGetQuota, attr.Project, unsafe.Pointer(&got)); err != nil {
		return err
	}
	want := acquisitionQuota(attr.Project, scratch, os.Getpagesize())
	if got.BlockHard == 0 || got.InodeHard == 0 || got.BlockHard > want.BlockHard || got.InodeHard > want.InodeHard {
		return errors.New("acquisition workspace quota exceeds its approved limits")
	}
	return nil
}
