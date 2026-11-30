package link

import (
	"errors"
	"sync"
)

// errWriteQueueFull is returned when a message cannot be handed to the writer
// without waiting. Every handoff either succeeds or reports this; none of
// them blocks inside the queue itself, so the reader can offer and return
// while a worker that has somewhere to wait may choose to.
var errWriteQueueFull = errors.New("link: writer queue is full")

// errControlQueueFull is returned when a control action cannot be queued.
//
// It is not a request-scoped failure. A control action is what frees
// resources or stops a source, so it has nowhere safe to shed to, and the
// reservation below is sized so a routine one always fits. Reaching this is
// an unrecoverable link-scoped fault: the connection closes and every request
// on it fails explicitly.
var errControlQueueFull = errors.New("link: control queue is full")

// outbound is one message waiting for the writer.
type outbound struct {
	data []byte
	key  requestKey
	// reserved marks a control item occupying its request's reserved slot, so
	// the slot is returned when the item is written.
	reserved bool
}

// outQueue is one request's bounded output, in the order the request produced
// it. Ordering within a request is absolute: a terminal result never overtakes
// content the same request already queued.
type outQueue struct {
	items [][]byte
	// queued reports that this key is in the rotation, which keeps a key from
	// appearing in it twice and taking two turns.
	queued bool
	// retired marks a finished request. Its queue is dropped once drained,
	// rather than at retirement, because its result may still be in it.
	retired bool
}

// sendQueues is everything waiting for the single writer: a bounded output
// queue per request, serviced in a fair rotation, and one bounded control
// queue for the link.
//
// Fairness is an ordering discipline and nothing more. It bounds how many of
// another request's messages may be interposed before yours -- one per
// request per turn -- and bounds nothing in wall-clock terms. When the shared
// transport stalls the rotation keeps its turn order and every request waits
// together. There is no credit scheme, no per-request window and no
// negotiated share.
type sendQueues struct {
	mu     sync.Mutex
	closed bool

	// wake carries at most one pending token. The writer parks on it when
	// every queue is empty; an offer that finds it full has nothing to do,
	// because the token already there will wake the writer just the same.
	wake chan struct{}

	// control holds cancellation, cleanup and any other action that must not
	// wait behind a slow request's content. It is drained ahead of the
	// rotation for exactly that reason, and cannot starve it: every item in
	// it is consumed and the reservation below bounds how many there can be.
	control []outbound
	// unreserved counts control items not covered by a per-request
	// reservation. Only these contend for the base capacity.
	unreserved int
	// reserved holds the keys whose one reserved control slot is in use. Each
	// request may always queue one control action, which is what makes
	// routine cleanup fit by construction and the overflow above unreachable.
	reserved map[requestKey]struct{}

	// ring is the rotation: the keys with output pending, in turn order, each
	// appearing at most once.
	ring   []requestKey
	queues map[requestKey]*outQueue

	// progress is closed and replaced whenever an item leaves a queue, waking
	// workers waiting for room. One broadcast rather than a channel per
	// request: a spurious wake costs a re-check, and the alternative is
	// lifecycle for a channel whose owner may already have been retired.
	progress chan struct{}

	// inFlight marks an item the writer has taken and not yet written. A
	// drained link is one with empty queues *and* nothing in flight; an empty
	// queue alone would report a message still on its way to the socket as
	// already sent.
	inFlight bool
	waiters  []chan struct{}
}

func newSendQueues() *sendQueues {
	return &sendQueues{
		wake:     make(chan struct{}, 1),
		reserved: map[requestKey]struct{}{},
		queues:   map[requestKey]*outQueue{},
		progress: make(chan struct{}),
	}
}

// offer hands one message to a request's output queue without waiting.
//
// leaveTerminalSlot keeps the last slot free, and content sets it: an outcome
// is never lost to overflow, so a request whose queue fills still has room to
// say so. A result, a cancel-refusal and an outgoing request do not set it,
// because each of those *is* the message the slot exists for.
func (s *sendQueues) offer(key requestKey, data []byte, capacity int, leaveTerminalSlot bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errLinkClosed
	}

	limit := capacity
	if leaveTerminalSlot {
		limit = capacity - 1
	}
	q := s.queues[key]
	if q == nil {
		q = &outQueue{}
		s.queues[key] = q
	}
	if len(q.items) >= limit {
		// A refusal must not leave a queue behind. The caller may never
		// retire this identifier -- a request whose first message could not
		// be sent was never started -- and an empty queue nobody will claim
		// is a slow leak on a link that lives for days.
		if len(q.items) == 0 {
			delete(s.queues, key)
		}
		return errWriteQueueFull
	}

	q.items = append(q.items, data)
	if !q.queued {
		q.queued = true
		s.ring = append(s.ring, key)
	}
	s.signalLocked()
	return nil
}

// offerControl queues a control action.
//
// A reserved action is one the request is entitled to -- its cancel, its
// cleanup -- and is accepted whatever the queue's depth, once per request.
// Anything beyond that entitlement contends for the base capacity, and being
// refused there is the link-scoped fault errControlQueueFull describes.
func (s *sendQueues) offerControl(key requestKey, data []byte, capacity int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errLinkClosed
	}

	_, held := s.reserved[key]
	reserved := !held
	if !reserved {
		if s.unreserved >= capacity {
			return errControlQueueFull
		}
		s.unreserved++
	} else {
		s.reserved[key] = struct{}{}
	}

	s.control = append(s.control, outbound{data: data, key: key, reserved: reserved})
	s.signalLocked()
	return nil
}

// take returns the next message to write, or reports that nothing is waiting.
//
// Control first, then one message from the request whose turn it is, which is
// then sent to the back of the rotation if it still has output. Taking only
// one message per turn is what bounds interposition: a high-volume retrieval
// gets one message ahead of a low-volume sibling, never a burst.
func (s *sendQueues) take() (outbound, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.control) > 0 {
		item := s.control[0]
		s.control = s.control[1:]
		if item.reserved {
			delete(s.reserved, item.key)
		} else {
			s.unreserved--
		}
		s.startedLocked()
		return item, true
	}

	for len(s.ring) > 0 {
		key := s.ring[0]
		s.ring = s.ring[1:]

		q := s.queues[key]
		if q == nil || len(q.items) == 0 {
			// A retired request drained between turns.
			if q != nil {
				q.queued = false
				s.dropIfDoneLocked(key, q)
			}
			continue
		}

		data := q.items[0]
		q.items = q.items[1:]
		if len(q.items) > 0 {
			s.ring = append(s.ring, key)
		} else {
			q.queued = false
			s.dropIfDoneLocked(key, q)
		}
		s.startedLocked()
		return outbound{data: data, key: key}, true
	}

	return outbound{}, false
}

// written reports that the item take returned has reached the socket, or
// failed trying. Either way it is no longer in flight.
func (s *sendQueues) written() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = false
	s.notifyDrainedLocked()
}

// retire marks a request finished. Its queue survives until drained, because
// the result that ended it may still be in the queue.
func (s *sendQueues) retire(key requestKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[key]
	if q == nil {
		return
	}
	q.retired = true
	s.dropIfDoneLocked(key, q)
}

// progressSignal is closed the next time an item leaves a queue. A worker
// waiting for room reads it before it offers, so a slot freed in between is
// never missed.
func (s *sendQueues) progressSignal() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress
}

// drainedSignal is closed once every queue is empty and nothing is in flight.
// It is how shutdown knows the Close frame really is last: a queue-length
// check would not do, since the writer can have taken a message and not yet
// written it.
func (s *sendQueues) drainedSignal() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()

	ch := make(chan struct{})
	if s.emptyLocked() && !s.inFlight {
		close(ch)
		return ch
	}
	s.waiters = append(s.waiters, ch)
	return ch
}

// close stops accepting work and releases everyone waiting. A waiter left
// parked on a link that has ended would wait for a writer that is gone.
func (s *sendQueues) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for _, w := range s.waiters {
		close(w)
	}
	s.waiters = nil
	close(s.progress)
	s.progress = make(chan struct{})
}

func (s *sendQueues) emptyLocked() bool {
	return len(s.control) == 0 && len(s.ring) == 0
}

func (s *sendQueues) startedLocked() {
	s.inFlight = true
	close(s.progress)
	s.progress = make(chan struct{})
}

func (s *sendQueues) dropIfDoneLocked(key requestKey, q *outQueue) {
	if q.retired && len(q.items) == 0 {
		delete(s.queues, key)
	}
}

func (s *sendQueues) notifyDrainedLocked() {
	if !s.emptyLocked() || s.inFlight {
		return
	}
	for _, w := range s.waiters {
		close(w)
	}
	s.waiters = nil
}

func (s *sendQueues) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
