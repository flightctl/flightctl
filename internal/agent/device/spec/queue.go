package spec

import (
	"container/heap"
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
)

// requeueState represents the state of a queued template version.
type requeueState struct {
	// version is the state which is tracked for this template version.
	version int64
	// nextAvailable is the time when the template version is available to be retrieved from the queue.
	nextAvailable time.Time
	// tries is the number of times the template version has been requeued.
	tries int
	// downloadPolicySatisfied indicates if the download policy is satisfied.
	// this state only needs to be met once.
	downloadPolicySatisfied bool
	// updatePolicySatisfied indicates if the update policy is satisfied. this
	// state only needs to be met once.
	updatePolicySatisfied bool
	// renderedVersion and specHash identify the exact spec to which the
	// admission flags belong. A version alone is not sufficient because a
	// rendered version can be regenerated for changed content.
	renderedVersion string
	specHash        string
	// held marks a version that an in-progress phase still owns. Held versions
	// are not retryable failures: they bypass backoff, do not consume tries,
	// and are superseded by any newer version.
	held bool
}

type queueManager struct {
	queue         *queue
	policyManager policy.Manager
	// failedVersions tracks rendered versions that have permanently failed.
	// Once a version fails, it will not be retried.
	failedVersions map[int64]struct{}
	// failedSpecHashes tracks spec content hashes that have permanently failed.
	// This is necessary because console sessions can be added to a failed spec,
	// which bumps the rendered version but keeps the same spec hash. Without
	// tracking failed hashes, the agent would repeatedly attempt to apply the
	// same failed spec content (e.g., a bad OS image) each time a console is added.
	failedSpecHashes map[string]struct{}
	requeueLookup    map[int64]*requeueState
	specCache        *cache
	// maxRetries is the number of times a template version can be requeued before being removed.
	// A value of 0 means infinite retries.
	maxRetries int
	// pollConfig contains the backoff configuration for retries
	pollConfig     poll.Config
	admissionStore policyAdmissionStore

	log *log.PrefixLogger
}

// newQueueManager returns a new queue manager.
func newQueueManager(
	maxSize int,
	maxRetries int,
	pollConfig poll.Config,
	policyManager policy.Manager,
	specCache *cache,
	log *log.PrefixLogger,
	admissionStores ...policyAdmissionStore,
) PriorityQueue {
	var admissionStore policyAdmissionStore
	if len(admissionStores) > 0 {
		admissionStore = admissionStores[0]
	}
	return &queueManager{
		queue:            newQueue(log, maxSize),
		policyManager:    policyManager,
		specCache:        specCache,
		failedVersions:   make(map[int64]struct{}),
		failedSpecHashes: make(map[string]struct{}),
		requeueLookup:    make(map[int64]*requeueState),
		maxRetries:       maxRetries,
		pollConfig:       pollConfig,
		admissionStore:   admissionStore,
		log:              log,
	}
}

func (m *queueManager) Add(ctx context.Context, device *v1beta1.Device) {
	if ctx.Err() != nil {
		return
	}

	if device.Spec == nil {
		m.log.Errorf("Skipping device with nil spec: %s", device.Version())
		return
	}

	item, err := newItem(device)
	if err != nil {
		m.log.Errorf("Failed to create queue item: %v", err)
		return
	}
	proposedVersion := item.Version
	if _, failed := m.failedVersions[proposedVersion]; failed {
		m.log.Debugf("Skipping adding failed template version: %d", proposedVersion)
		return
	}

	// Check if the spec content hash has previously failed. This catches the case
	// where a console session is added to a failed spec: the rendered version
	// increments but the spec hash remains the same, so we can detect that the
	// underlying spec content has already failed.
	specHash := device.SpecHash()
	if specHash != "" {
		if _, failed := m.failedSpecHashes[specHash]; failed {
			m.log.Debugf("Skipping spec with failed hash: %s (version %d)", specHash, proposedVersion)
			return
		}
	}
	currentRenderedVersion, err := stringToInt64(m.specCache.current.renderedVersion)
	if err != nil {
		m.log.Errorf("Failed to parse device version: %s error: %v", device.Version(), err)
		return
	}
	if proposedVersion < currentRenderedVersion {
		m.log.Errorf("Skipping adding template version less than current rendered version: %d < %d", proposedVersion, currentRenderedVersion)
		return
	}

	m.pruneRequeueStatus()
	m.dropSupersededHeld(proposedVersion)

	state := m.getOrCreateRequeueState(ctx, proposedVersion, device.Version(), specHash)
	if m.shouldEnforceDelay(state) {
		m.log.Debugf("Enforcing resync delay for version: %d", proposedVersion)
	}

	if m.hasExceededMaxRetries(state, proposedVersion) {
		m.setFailed(proposedVersion, specHash)
		return
	}

	m.queue.Add(item)
}

func (m *queueManager) Remove(version int64) {
	m.queue.Remove(version)
}

func (m *queueManager) Next(ctx context.Context) (*v1beta1.Device, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	item, ok := m.queue.Pop()
	if !ok {
		return nil, false
	}
	version := item.Version

	m.log.Tracef("Evaluating template version: %d", version)
	now := time.Now()
	requeue := m.getOrCreateRequeueState(ctx, version, item.Spec.Version(), item.Spec.SpecHash())
	if !requeue.held && now.Before(requeue.nextAvailable) {
		m.queue.Add(item)
		m.log.Tracef("Template version %d requeue is currently in backoff. Available after: %s", version, requeue.nextAvailable.Format(time.RFC3339Nano))
		return nil, false
	}

	// currently it's useful to allow specs to be consumed if the download policy is satisfied
	// even if the updatePolicy isn't
	if !requeue.downloadPolicySatisfied && !requeue.updatePolicySatisfied {
		m.log.Debugf("Template version %d policies are not satisfied skipping...", version)
		m.queue.Add(item)
		return item.Spec, false
	}

	if item.Spec != nil {
		m.log.Debugf("Retrieved template version from the queue: %d", version)
		if !requeue.held {
			requeue.nextAvailable = time.Time{}
			requeue.tries++
		}
		return item.Spec, true
	}

	m.log.Errorf("Dropping template version %d from queue: missing or invalid spec", version)
	return nil, false
}

func (m *queueManager) CheckPolicy(ctx context.Context, policyType policy.Type, version string) error {
	v, err := stringToInt64(version)
	if err != nil {
		return err
	}
	requeue, exists := m.requeueLookup[v]
	if !exists {
		// this would be very unexpected so we would need to requeue the version
		return fmt.Errorf("%w: %w: not found: version: %d", errors.ErrRetryable, errors.ErrPolicyCheckFailed, v)
	}
	m.log.Debugf("Requeue state: %+v", requeue)

	switch policyType {
	case policy.Download:
		if requeue.downloadPolicySatisfied {
			return nil
		}
		return errors.ErrDownloadPolicyNotReady
	case policy.Update:
		if requeue.updatePolicySatisfied {
			return nil
		}
		return errors.ErrUpdatePolicyNotReady
	default:
		return fmt.Errorf("%w: %s", errors.ErrInvalidPolicyType, policyType)
	}
}

// SetFailed marks a spec as permanently failed by both version and content hash.
// Both are tracked because console additions can bump the version while keeping
// the same spec content - tracking the hash prevents retrying the same failed content.
func (m *queueManager) SetFailed(version int64, specHash string) {
	m.setFailed(version, specHash)
}

func (m *queueManager) setFailed(version int64, specHash string) {
	m.failedVersions[version] = struct{}{}
	if specHash != "" {
		m.failedSpecHashes[specHash] = struct{}{}
	}
	delete(m.requeueLookup, version)
	m.queue.Remove(version)
}

// IsFailed returns true if either the version or the spec hash has been marked
// as failed. Checking both is necessary because a new version with the same
// content hash should still be considered failed.
func (m *queueManager) IsFailed(version int64, specHash string) bool {
	if _, ok := m.failedVersions[version]; ok {
		return true
	}
	if specHash != "" {
		if _, ok := m.failedSpecHashes[specHash]; ok {
			return true
		}
	}
	return false
}

// SetHeld marks a version that an in-progress phase still owns. A held version
// is retried on the next sync without backoff until the phase releases it.
// The retry schedule is left untouched: releasing a hold resumes whatever was
// already scheduled, and a version that was never held keeps its deadline.
func (m *queueManager) SetHeld(version int64, held bool) {
	state, exists := m.requeueLookup[version]
	if !exists || state.held == held {
		return
	}
	state.held = held
}

// dropSupersededHeld removes held versions that a newer version replaces so a
// held spec cannot starve the queue while the phase observes the new spec.
func (m *queueManager) dropSupersededHeld(version int64) {
	for heldVersion, state := range m.requeueLookup {
		if !state.held || heldVersion >= version {
			continue
		}
		m.log.Debugf("Superseding held template version: %d", heldVersion)
		delete(m.requeueLookup, heldVersion)
		m.queue.Remove(heldVersion)
	}
}

func (m *queueManager) getOrCreateRequeueState(ctx context.Context, version int64, renderedVersion, specHash string) *requeueState {
	state, exists := m.requeueLookup[version]
	if !exists || state.renderedVersion != renderedVersion || state.specHash != specHash {
		m.log.Debugf("Initializing requeueState for version %d", version)
		state = &requeueState{
			version:         version,
			renderedVersion: renderedVersion,
			specHash:        specHash,
		}
		if m.admissionStore != nil {
			if admission, ok := m.admissionStore.Load(renderedVersion, specHash); ok {
				state.downloadPolicySatisfied = admission.downloadPolicySatisfied
				state.updatePolicySatisfied = admission.updatePolicySatisfied
			}
		}
		m.requeueLookup[version] = state
	}

	if m.updatePolicy(ctx, state) {
		m.log.Debugf("Policy updated for version %d", version)
	}

	return state
}

func (m *queueManager) shouldEnforceDelay(state *requeueState) bool {
	if state.held || state.tries == 0 {
		return false
	}

	if state.nextAvailable.IsZero() {
		// incremental delay based on tries
		delay := m.calculateBackoffDelay(state.tries)
		state.nextAvailable = time.Now().Add(delay)
		m.log.Debugf("Incremental delay enforced for version: %d: until: %s", state.version, state.nextAvailable.Format(time.RFC3339))
		return true
	}
	return false
}

func (m *queueManager) calculateBackoffDelay(tries int) time.Duration {
	return poll.CalculateBackoffDelay(&m.pollConfig, tries)
}

func (m *queueManager) hasExceededMaxRetries(state *requeueState, version int64) bool {
	if m.maxRetries > 0 && state.tries >= m.maxRetries {
		m.log.Debugf("Max retries exceeded for version: %d", version)
		return true
	}
	return false
}

// updatePolicy calls into the policyManager to check if the policy have been
// satisfied since the last call an updates accordingly returns true if the
// policy has changed.
func (m *queueManager) updatePolicy(ctx context.Context, requeue *requeueState) bool {
	updated := *requeue
	if !requeue.downloadPolicySatisfied {
		if m.policyManager.IsReady(ctx, policy.Download) {
			updated.downloadPolicySatisfied = true
		}
	}

	if !requeue.updatePolicySatisfied {
		if m.policyManager.IsReady(ctx, policy.Update) {
			updated.updatePolicySatisfied = true
		}
	}

	changed := updated.downloadPolicySatisfied != requeue.downloadPolicySatisfied || updated.updatePolicySatisfied != requeue.updatePolicySatisfied
	if !changed {
		return false
	}
	if m.admissionStore != nil {
		if err := m.admissionStore.Save(updated.renderedVersion, updated.specHash, policyAdmission{
			downloadPolicySatisfied: updated.downloadPolicySatisfied,
			updatePolicySatisfied:   updated.updatePolicySatisfied,
		}); err != nil {
			m.log.Errorf("Failed to persist policy admission for version %s: %v", updated.renderedVersion, err)
			return false
		}
	}
	*requeue = updated
	return true
}

func (m *queueManager) pruneRequeueStatus() {
	maxRequeueSize := 5 * m.queue.maxSize
	if m.queue.maxSize == 0 {
		return
	}

	if len(m.requeueLookup) > maxRequeueSize {
		var minVersion int64
		var initialized bool

		for version, state := range m.requeueLookup {
			if !initialized || version < minVersion && state.tries > 0 {
				minVersion = version
				initialized = true
			}
		}
		if initialized {
			delete(m.requeueLookup, minVersion)
			m.log.Debugf("Evicted lowest template version: %d", minVersion)
		}
	}
}

type queue struct {
	heap    ItemHeap
	items   map[int64]*Item
	maxSize int
	log     *log.PrefixLogger
}

// newQueue creates a new queue that orders items by version.
// If maxSize is exceeded, the lowest version is removed.
func newQueue(log *log.PrefixLogger, maxSize int) *queue {
	return &queue{
		heap:    make(ItemHeap, 0),
		items:   make(map[int64]*Item),
		maxSize: maxSize,
		log:     log,
	}
}

func (q *queue) Add(item *Item) {
	version := item.Version
	if _, exists := q.items[version]; exists {
		q.log.Tracef("Skipping item with version %d already in queue", version)
		return
	}

	// enforce max size
	if q.maxSize > 0 && q.heap.Len() > 0 && len(q.items) >= q.maxSize {
		// evict the lowest version from the queue
		removed := heap.Pop(&q.heap).(*Item)
		delete(q.items, removed.Version)
		q.log.Debugf("Queue exceeded max size, evicted version: %d", removed.Version)
	}

	q.items[version] = item
	heap.Push(&q.heap, item)
	q.log.Tracef("Added item version %d, heap size now %d", version, q.heap.Len())
}

func (q *queue) Pop() (*Item, bool) {
	if q.heap.Len() == 0 {
		return nil, false
	}
	item := heap.Pop(&q.heap).(*Item)
	delete(q.items, item.Version)
	q.log.Tracef("Popped item version %d, heap size now %d", item.Version, q.heap.Len())
	return item, true
}

func (q *queue) Size() int {
	return len(q.items)
}

// IsEmpty returns true if the queue is empty.
func (q *queue) IsEmpty() bool {
	return q.Size() == 0
}

func (q *queue) Clear() {
	q.items = make(map[int64]*Item)
	q.heap = make(ItemHeap, 0)
}

func (q *queue) Remove(version int64) {
	q.log.Tracef("Removing item version: %d", version)
	delete(q.items, version)

	// ensure heap removal
	for i, heapItem := range q.heap {
		if heapItem.Version == version {
			q.log.Tracef("Removing item version from heap: %d", version)
			heap.Remove(&q.heap, i)
			break
		}
	}
}

type Item struct {
	Version int64
	Spec    *v1beta1.Device
}

// newItem creates a new queue item.
func newItem(data *v1beta1.Device) (*Item, error) {
	version, err := stringToInt64(data.Version())
	if err != nil {
		return nil, err
	}
	return &Item{
		Spec:    data,
		Version: version,
	}, nil
}

// ItemHeap is a priority queue that orders items by version.
type ItemHeap []*Item

func (h ItemHeap) Len() int {
	return len(h)
}

func (h ItemHeap) Less(i, j int) bool {
	return h[i].Version < h[j].Version
}

func (h ItemHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *ItemHeap) Push(x interface{}) {
	*h = append(*h, x.(*Item))
}

func (h *ItemHeap) Pop() interface{} {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[0 : n-1]
	return item
}

func stringToInt64(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errors.ErrInt64Conversion, err)
	}
	if i < 0 {
		return 0, fmt.Errorf("%w: version number: %d", errors.ErrNegativeValue, i)
	}
	return i, nil
}
