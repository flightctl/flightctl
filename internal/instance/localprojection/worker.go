// Package localprojection projects local devices into the federated
// all_devices inventory and repairs missed dirty keys.
package localprojection

import (
	"context"
	"errors"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/projection"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

const (
	// LocalInstance is the default source instance for local devices.
	LocalInstance = projection.LocalInstance
	// DefaultBatchSize bounds the number of dirty keys processed in one run.
	DefaultBatchSize = 500
	// DefaultProjectionInterval is how often dirty keys are resolved.
	DefaultProjectionInterval = 10 * time.Second
	// DefaultReconciliationInterval is how often local device keys are
	// compared with the local rows in all_devices.
	DefaultReconciliationInterval = time.Hour
)

// StoreAPI is the local projection worker's key, device, and source-instance
// reference access. The reference methods must only resolve objects of this
// instance; they never resolve against another instance's objects.
type StoreAPI interface {
	WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error
	ListDirty(ctx context.Context, limit int) ([]model.FederatedDeviceDirty, error)
	LockDirty(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDeviceDirty, error)
	DeleteDirty(ctx context.Context, orgID uuid.UUID, fingerprint string) error
	GetDevice(ctx context.Context, orgID uuid.UUID, name string) (*model.Device, error)
	GetFleet(ctx context.Context, orgID uuid.UUID, name string) (*domain.Fleet, error)
	GetCatalogItem(ctx context.Context, orgID uuid.UUID, catalogName, itemName string) (*domain.CatalogItem, error)
	GetRepository(ctx context.Context, orgID uuid.UUID, name string) (*domain.Repository, error)
	ReconcileLocalKeys(ctx context.Context) (missing int64, orphaned int64, err error)
}

// Inventory is the write side of the federated inventory.
type Inventory interface {
	Upsert(ctx context.Context, device *model.FederatedDevice) error
	Delete(ctx context.Context, orgID uuid.UUID, fingerprint string) (bool, error)
}

// Config controls the local projection worker.
type Config struct {
	// SourceInstance is the identity recorded as the owner of local devices.
	// It defaults to projection.LocalInstance.
	SourceInstance string
	// BatchSize bounds one projection run. It defaults to DefaultBatchSize.
	BatchSize int
}

// ProjectionResult summarizes one projection run.
type ProjectionResult struct {
	Keys      int
	Projected int
	Deleted   int
	Failed    int
}

// ReconcileResult summarizes one key reconciliation and the projection run
// that repairs the keys it found.
type ReconcileResult struct {
	MissingKeys  int64
	OrphanedKeys int64
	Projection   ProjectionResult
}

type keyOutcome int

const (
	outcomeNone keyOutcome = iota
	outcomeProjected
	outcomeDeleted
)

// Worker resolves dirty local device keys into all_devices rows.
type Worker struct {
	log            logrus.FieldLogger
	store          StoreAPI
	inventory      Inventory
	builder        *projection.Builder
	sourceInstance string
	batchSize      int
}

// NewWorker creates a local projection worker.
func NewWorker(store StoreAPI, inventory Inventory, cfg Config, log logrus.FieldLogger) (*Worker, error) {
	if store == nil {
		return nil, errors.New("local projection store is required")
	}
	if inventory == nil {
		return nil, errors.New("federated inventory store is required")
	}
	if log == nil {
		log = logrus.New()
	}
	if cfg.SourceInstance == "" {
		cfg.SourceInstance = projection.LocalInstance
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	return &Worker{
		log:            log,
		store:          store,
		inventory:      inventory,
		builder:        projection.NewBuilder(),
		sourceInstance: cfg.SourceInstance,
		batchSize:      cfg.BatchSize,
	}, nil
}

// Project resolves one batch of dirty keys. A failed key remains dirty and is
// retried on the next run.
func (w *Worker) Project(ctx context.Context) (ProjectionResult, error) {
	keys, err := w.store.ListDirty(ctx, w.batchSize)
	if err != nil {
		return ProjectionResult{}, err
	}

	result := ProjectionResult{Keys: len(keys)}
	errs := make([]error, 0)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		outcome, err := w.projectKey(ctx, key)
		if err != nil {
			result.Failed++
			errs = append(errs, err)
			w.log.WithError(err).
				WithField("org_id", key.OrgID).
				WithField("fingerprint", key.Fingerprint).
				Warn("Failed to project local device")
			continue
		}
		switch outcome {
		case outcomeProjected:
			result.Projected++
		case outcomeDeleted:
			result.Deleted++
		}
	}
	return result, errors.Join(errs...)
}

// Reconcile repairs missed dirty keys by comparing local device keys with the
// local all_devices rows, then resolves the keys it recorded.
func (w *Worker) Reconcile(ctx context.Context) (ReconcileResult, error) {
	missing, orphaned, err := w.store.ReconcileLocalKeys(ctx)
	if err != nil {
		return ReconcileResult{}, err
	}
	result := ReconcileResult{MissingKeys: missing, OrphanedKeys: orphaned}
	projectionResult, err := w.Project(ctx)
	result.Projection = projectionResult
	return result, err
}

func (w *Worker) projectKey(ctx context.Context, key model.FederatedDeviceDirty) (keyOutcome, error) {
	outcome := outcomeNone
	err := w.store.WithTransaction(ctx, func(txCtx context.Context) error {
		current, err := w.store.LockDirty(txCtx, key.OrgID, key.Fingerprint)
		if err != nil || current == nil {
			return err
		}

		if current.Deleted {
			if err := w.deleteProjection(txCtx, current.OrgID, current.Fingerprint); err != nil {
				return err
			}
			outcome = outcomeDeleted
			return w.store.DeleteDirty(txCtx, current.OrgID, current.Fingerprint)
		}

		device, err := w.store.GetDevice(txCtx, current.OrgID, current.Fingerprint)
		if err != nil {
			return err
		}
		if device == nil {
			// The device disappeared without a delete trigger. Remove the
			// stale projection and the dirty key.
			if err := w.deleteProjection(txCtx, current.OrgID, current.Fingerprint); err != nil {
				return err
			}
			outcome = outcomeDeleted
			return w.store.DeleteDirty(txCtx, current.OrgID, current.Fingerprint)
		}

		projected, err := w.builder.BuildDeviceWithReferences(txCtx, device, projection.Source{
			Instance:     w.sourceInstance,
			Organization: current.OrgID.String(),
			IsLocal:      true,
		}, w.store)
		if err != nil {
			return err
		}
		if err := w.inventory.Upsert(txCtx, projected); err != nil {
			return err
		}
		outcome = outcomeProjected
		return w.store.DeleteDirty(txCtx, current.OrgID, current.Fingerprint)
	})
	if err != nil {
		return outcomeNone, err
	}
	return outcome, nil
}

func (w *Worker) deleteProjection(ctx context.Context, orgID uuid.UUID, fingerprint string) error {
	_, err := w.inventory.Delete(ctx, orgID, fingerprint)
	return err
}
