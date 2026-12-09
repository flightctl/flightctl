package infra

import "context"

// UpdaterCatalogActivator rolls an existing dedicated deployment to a complete
// firmware updater catalog revision.
type UpdaterCatalogActivator interface {
	Activate(ctx context.Context, release, chart string, revision int64, catalog []byte) error
}
