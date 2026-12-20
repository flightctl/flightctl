package fileio

import (
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"golang.org/x/sys/unix"
)

// maxLinkHops matches the Linux limit on symbolic links followed in one lookup.
const maxLinkHops = 40

func (rw *readWriter) ResolveTrustedPath(p string) (string, error) {
	return resolveTrustedPath(rw.PathFor("/"), os.Geteuid(), p)
}

// resolveTrustedPath walks p component by component beneath root. Only root or
// euid can place a link in a trusted directory, so following it cannot let
// another account redirect the result.
func resolveTrustedPath(root string, euid int, p string) (string, error) {
	if !path.IsAbs(p) || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("resolve %w: %w", errors.WithElement(p), errors.ErrInvalidPath)
	}
	rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open root %w: %w", errors.WithElement(root), err)
	}
	// fds[i] is the directory reached by names[:i].
	fds := []int{rootFD}
	var names []string
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	// logical keeps unresolved components verbatim so that a missing parent
	// followed by ".." still fails in the caller's open.
	logical := func(extra ...string) string {
		parts := append([]string(nil), names...)
		for _, part := range extra {
			if part != "" && part != "." {
				parts = append(parts, part)
			}
		}
		return "/" + strings.Join(parts, "/")
	}
	pending := strings.Split(p, "/")
	hops := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(names) > 0 {
				_ = unix.Close(fds[len(fds)-1])
				fds, names = fds[:len(fds)-1], names[:len(names)-1]
			}
			continue
		}
		dir := fds[len(fds)-1]
		var st unix.Stat_t
		if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return logical(append([]string{name}, pending...)...), nil
			}
			return "", fmt.Errorf("stat %w: %w", errors.WithElement(logical(name)), err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return "", fmt.Errorf("open directory %w: %w", errors.WithElement(logical(name)), err)
			}
			fds, names = append(fds, fd), append(names, name)
		case unix.S_IFLNK:
			if hops++; hops > maxLinkHops {
				return "", fmt.Errorf("resolve %w: %w", errors.WithElement(p), unix.ELOOP)
			}
			var parent unix.Stat_t
			if err := unix.Fstat(dir, &parent); err != nil {
				return "", fmt.Errorf("stat directory %w: %w", errors.WithElement(logical()), err)
			}
			if err := checkTrustedDir(&parent, euid, logical()); err != nil {
				return "", fmt.Errorf("%w: symbolic link %q: %w", errors.ErrUnsafeFileType, name, err)
			}
			target, err := readlinkat(dir, name)
			if err != nil {
				return "", fmt.Errorf("read symbolic link %w: %w", errors.WithElement(logical(name)), err)
			}
			if path.IsAbs(target) {
				for _, fd := range fds[1:] {
					_ = unix.Close(fd)
				}
				fds, names = fds[:1], nil
			}
			pending = append(strings.Split(target, "/"), pending...)
		default:
			return logical(append([]string{name}, pending...)...), nil
		}
	}
	return logical(), nil
}

func readlinkat(dir int, name string) (string, error) {
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(dir, name, buf)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", unix.ENOENT
	}
	if n == len(buf) {
		return "", unix.ENAMETOOLONG
	}
	return string(buf[:n]), nil
}
