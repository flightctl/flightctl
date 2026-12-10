package link

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
)

// responder is the Responder handed to a handler. It is scoped to one
// request: a handler cannot reach the link or a sibling through it.
type responder struct {
	endpoint *Endpoint
	key      requestKey
	state    *requestState
	// ctx is the request's own context. Data waits on it rather than on the
	// link's, so backpressure on a cancelled request ends with the request.
	ctx context.Context
}

var errOutcomeFixed = errors.New("link: request outcome is already fixed")

// Data enqueues one non-terminal response for this request, waiting for room
// in this request's output queue if there is none.
//
// Waiting is the designed behaviour and not a fallback: a bounded output
// queue is how a worker is made to stop reading its source rather than
// accumulate output the link cannot yet carry. It waits only on its own
// request -- a sibling's queue being full is not this one's concern, and the
// reader never reaches this path at all.
//
// Content and result are distinct arms, so a failing outcome can never arrive
// fused to payload bytes; EncodeResponse refuses a terminal result outright.
// The draining check, the resultSent check and the enqueue are all under e.mu
// so Data cannot follow a committed Result on overlap and cannot land after
// the writer barrier.
func (r *responder) Data(resp *wirepb.Response) error {
	if r.state.resultSent.Load() {
		return errOutcomeFixed
	}
	data, err := protocol.EncodeResponse(string(r.key), resp)
	if err != nil {
		return err
	}
	return r.endpoint.enqueueBlocking(r.ctx, r.key, r.state, data)
}

// Result fixes this request's outcome. Only the first call takes effect.
func (r *responder) Result(code protocol.Code, message string) error {
	return r.endpoint.sendResultOnce(r.key, r.state, code, message)
}

// ringSet is a bounded set with first-in-first-out eviction. It holds the
// recently-completed identifiers against which a stale duplicate request is
// recognised.
//
// It is sized as an implementation constant, so the guarantee it supports is
// stated at the strength it holds: a request naming a currently active
// identifier is always detected, one naming an identifier still in this set
// is dropped as a stale duplicate, and one naming an evicted identifier is
// indistinguishable from a new request.
//
// It carries no lock of its own; the endpoint holds its mutex across every
// call.
type ringSet struct {
	capacity int
	order    []requestKey
	next     int
	members  map[requestKey]struct{}
}

func newRingSet(capacity int) *ringSet {
	if capacity < 1 {
		capacity = 1
	}
	return &ringSet{
		capacity: capacity,
		order:    make([]requestKey, 0, capacity),
		members:  make(map[requestKey]struct{}, capacity),
	}
}

func (s *ringSet) has(k requestKey) bool {
	_, ok := s.members[k]
	return ok
}

func (s *ringSet) add(k requestKey) {
	if s.has(k) {
		return
	}
	if len(s.order) < s.capacity {
		s.order = append(s.order, k)
		s.members[k] = struct{}{}
		return
	}
	delete(s.members, s.order[s.next])
	s.order[s.next] = k
	s.members[k] = struct{}{}
	s.next = (s.next + 1) % s.capacity
}

func (s *ringSet) len() int { return len(s.members) }
