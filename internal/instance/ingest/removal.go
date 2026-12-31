package ingest

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// RemovalRequest identifies inventory to delete. A nil Organization means
// every organization of the child (child removal). A non-nil Organization
// with an empty SourceOrg means every source organization of the child in
// that parent organization. Both set means one grant.
type RemovalRequest struct {
	InstanceID   string
	Organization *uuid.UUID
	SourceOrg    string
}

// Remover deletes child inventory in bounded batches. Requests are queued in
// memory and processed by Run; ProcessPending gives tests and embedders a
// deterministic synchronous drain.
type Remover struct {
	store     InventoryStore
	log       logrus.FieldLogger
	batchSize int

	mu      sync.Mutex
	pending []RemovalRequest
	wake    chan struct{}
}

// NewRemover creates a background inventory remover.
func NewRemover(store InventoryStore, log logrus.FieldLogger, batchSize int) *Remover {
	if log == nil {
		log = logrus.New()
	}
	if batchSize <= 0 {
		batchSize = DefaultRemovalBatchSize
	}
	return &Remover{
		store:     store,
		log:       log,
		batchSize: batchSize,
		wake:      make(chan struct{}, 1),
	}
}

// EnqueueChild queues removal of all inventory owned by a child instance.
func (r *Remover) EnqueueChild(instanceID string) {
	r.enqueue(RemovalRequest{InstanceID: instanceID})
}

// EnqueueGrant queues removal of the inventory reported under one child
// organization grant.
func (r *Remover) EnqueueGrant(parentOrgID uuid.UUID, instanceID, sourceOrg string) {
	orgID := parentOrgID
	r.enqueue(RemovalRequest{InstanceID: instanceID, Organization: &orgID, SourceOrg: sourceOrg})
}

func (r *Remover) enqueue(request RemovalRequest) {
	r.mu.Lock()
	r.pending = append(r.pending, request)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Remover) takePending() []RemovalRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pending
	r.pending = nil
	return pending
}

func (r *Remover) requeue(requests []RemovalRequest) {
	if len(requests) == 0 {
		return
	}
	r.mu.Lock()
	r.pending = append(requests, r.pending...)
	r.mu.Unlock()
}

// Run processes removal requests until ctx is cancelled.
func (r *Remover) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
			if err := r.ProcessPending(ctx); err != nil && ctx.Err() == nil {
				r.log.WithError(err).Warn("Failed to remove child device inventory")
			}
		}
	}
}

// ProcessPending drains the currently queued requests. A failed request and
// the requests behind it remain queued for the next run.
func (r *Remover) ProcessPending(ctx context.Context) error {
	pending := r.takePending()
	for index, request := range pending {
		if err := r.process(ctx, request); err != nil {
			r.requeue(pending[index:])
			return err
		}
	}
	return nil
}

func (r *Remover) process(ctx context.Context, request RemovalRequest) error {
	if request.Organization != nil {
		return r.deleteInBatches(ctx, *request.Organization, request.InstanceID, request.SourceOrg)
	}
	orgIDs, err := r.store.ListOrganizationsBySourceInstance(ctx, request.InstanceID)
	if err != nil {
		return err
	}
	for _, orgID := range orgIDs {
		if err := r.deleteInBatches(ctx, orgID, request.InstanceID, ""); err != nil {
			return err
		}
	}
	return nil
}

func (r *Remover) deleteInBatches(ctx context.Context, orgID uuid.UUID, instanceID, sourceOrg string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			deleted int64
			err     error
		)
		if sourceOrg == "" {
			deleted, err = r.store.DeleteByInstanceBatch(ctx, orgID, instanceID, r.batchSize)
		} else {
			deleted, err = r.store.DeleteBySourceBatch(ctx, orgID, instanceID, sourceOrg, r.batchSize)
		}
		if err != nil {
			return err
		}
		if deleted == 0 {
			return nil
		}
	}
}
