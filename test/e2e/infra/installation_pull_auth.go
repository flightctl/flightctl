// Package infra provides testcontainers-based infrastructure for E2E tests.
package infra

import "context"

// InstallationPullAuthSecret is the name of the Podman secret the Quadlet
// installation pull-auth helper creates and the worker mounts read-only.
// Keep in sync with cmd/flightctl-standalone/resolve_installation_pull_auth.go.
const InstallationPullAuthSecret = "flightctl-installation-pull-auth"

// InstallationPullAuthMountPath is the container-internal mount of the
// installation pull-auth secret.
const InstallationPullAuthMountPath = "/run/secrets/" + InstallationPullAuthSecret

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

// SecretAccessReviewer evaluates Secret authorization authoritatively through
// the cluster's authorization API. Only the Kubernetes provider implements it;
// tests type-assert RBACProvider and skip when unavailable.
type SecretAccessReviewer interface {
	// CanGetSecret reports whether the given service account is authorized to
	// get the named Secret, including grants routed through groups, wildcards,
	// and cluster-level bindings. Returns an error when the evaluation itself
	// fails; a false result is a definitive denial.
	CanGetSecret(ctx context.Context, namespace, saNamespace, saName, secretName string) (bool, error)
}
