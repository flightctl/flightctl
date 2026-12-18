// Package infra provides testcontainers-based infrastructure for E2E tests.
package infra

import "context"

// InstallationPullAuthProvider writes the rootful host credentials consumed by
// the Quadlet installation pull-auth helper. Only the Quadlet provider
// implements it; tests type-assert InfraProvider and skip when unavailable.
type InstallationPullAuthProvider interface {
	// SetInstallationPullAuth writes the rootful Docker auth document that
	// resolve-installation-pull-auth reads for each allowlisted registry at
	// worker startup. Entries with empty username or password are unusable.
	SetInstallationPullAuth(ctx context.Context, document []byte) error

	// ClearInstallationPullAuth removes the rootful auth document so worker
	// startup warns and continues without seeding from it.
	ClearInstallationPullAuth(ctx context.Context) error

	// ReadInstallationPullAuthSecret returns the current content of the
	// filtered Podman secret the helper creates for the worker's read-only
	// mount.
	ReadInstallationPullAuthSecret(ctx context.Context) ([]byte, error)
}
