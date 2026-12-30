package client

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
)

// The mount is only usable inside the rootless Podman namespace. Copy normal
// bundle files there as the application user. Do not follow image symlinks.
const copyRootlessImage = `
mountpoint=$(podman image mount -- "$1")
cleanup() {
    status=$?
    podman image unmount -- "$1" >/dev/null || {
        printf '%s\n' 'Failed to unmount image' >&2
        if [ "$status" -eq 0 ]; then status=1; fi
    }
    exit "$status"
}
trap 'cleanup "$1"' EXIT
trap 'exit 143' HUP INT TERM
case "$mountpoint" in
    /*) ;;
    *) printf '%s\n' 'Podman did not return an absolute mount path' >&2; exit 1 ;;
esac
(
    cd -- "$mountpoint"
    find . -mindepth 1 -type d -exec sh -ec '
        destination=$1
        shift
        for directory do
            mkdir -p -- "$destination/$directory"
        done
    ' sh "$2" {} +
    find . -type f -exec cp --parents --preserve=mode --target-directory="$2" -- {} +
)
`

func (p *Podman) copyRootlessContainerData(ctx context.Context, image, destPath string) error {
	destination, err := filepath.Abs(p.readWriter.PathFor(destPath))
	if err != nil {
		return fmt.Errorf("resolving image destination: %w", err)
	}
	if err := p.readWriter.MkdirAll(destPath, fileio.DefaultDirectoryPermissions); err != nil {
		return fmt.Errorf("creating image destination: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	cmd := p.exec.CommandContext(ctx, podmanCmd, "unshare", "sh", "-ec", copyRootlessImage, "sh", image, destination)
	cmd.Cancel = func() error { return executer.TerminateProcessGroup(cmd) }
	cmd.WaitDelay = 5 * time.Second
	if _, err := cmd.Output(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("copying rootless image %q: %w", image, ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			err = deviceerrors.FromStderr(strings.TrimSpace(string(exitErr.Stderr)), exitErr.ExitCode())
		}
		return fmt.Errorf("copying rootless image %q: %w", image, err)
	}
	return nil
}
