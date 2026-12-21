// Package quadlet provides Quadlet/systemd-specific implementations of the infra providers.
package quadlet

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/flightctl/flightctl/test/e2e/infra"
)

// installationAuthHostPath is the rootful auth file the installation pull-auth
// helper reads. The helper runs from a system unit where XDG_RUNTIME_DIR is
// unset, so containers/image resolves its default to the per-UID path —
// the same file rootful podman login writes on RHEL 9 / podman 5.x.
const installationAuthHostPath = "/run/containers/0/auth.json"

// installationAuthSecret is the filtered Podman secret the helper mounts into the worker.
// The secret name is shared with the infra package constant.
const installationAuthSecret = infra.InstallationPullAuthSecret

// SetInstallationPullAuth writes the rootful auth document consumed by the
// Quadlet installation pull-auth helper.
func (p *InfraProvider) SetInstallationPullAuth(ctx context.Context, document []byte) error {
	if len(document) == 0 {
		return fmt.Errorf("SetInstallationPullAuth: document is empty")
	}
	// The per-UID runtime directory may not exist before the first rootful
	// podman operation; create it privately so other local users cannot read
	// the credential file written beneath it.
	if _, err := p.runCommandWithOptionalStdinContext(ctx, nil, "mkdir", "-p", "-m", "0700", filepath.Dir(installationAuthHostPath)); err != nil {
		return fmt.Errorf("SetInstallationPullAuth: create %s: %w", filepath.Dir(installationAuthHostPath), err)
	}
	if err := p.writeHostFileContext(ctx, installationAuthHostPath, document); err != nil {
		return fmt.Errorf("SetInstallationPullAuth: write %s: %w", installationAuthHostPath, err)
	}
	if _, err := p.runCommandWithOptionalStdinContext(ctx, nil, "chmod", "0600", installationAuthHostPath); err != nil {
		return fmt.Errorf("SetInstallationPullAuth: chmod %s: %w", installationAuthHostPath, err)
	}
	return nil
}

// ClearInstallationPullAuth removes the rootful auth document so worker startup
// warns and continues without seeding from it.
func (p *InfraProvider) ClearInstallationPullAuth(ctx context.Context) error {
	if _, err := p.runCommandWithOptionalStdinContext(ctx, nil, "rm", "-f", installationAuthHostPath); err != nil {
		return fmt.Errorf("ClearInstallationPullAuth: remove %s: %w", installationAuthHostPath, err)
	}
	return nil
}

// ReadInstallationPullAuthSecret returns the current content of the filtered
// Podman secret the helper creates for the worker's read-only mount.
func (p *InfraProvider) ReadInstallationPullAuthSecret(ctx context.Context) ([]byte, error) {
	out, err := p.runCommandWithOptionalStdinContext(ctx, nil, "podman", "secret", "inspect", "--showsecret", installationAuthSecret)
	if err != nil {
		return nil, fmt.Errorf("ReadInstallationPullAuthSecret: inspect %s: %w", installationAuthSecret, err)
	}
	return []byte(out), nil
}
