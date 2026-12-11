package link

import (
	"errors"
	"fmt"
	"sync"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/gorilla/websocket"
)

// OriginatedQueueCapacity bounds one originated request's inbound queue. The
// last slot is reserved for the terminal result, so an outcome is never lost
// to overflow.
const OriginatedQueueCapacity = 32

// Event is one message the responder sent for a request this endpoint
// originated.
type Event struct {
	// Response carries exactly one arm: a non-terminal chunk, or the
	// terminal result that fixes this request's outcome.
	Response *wirepb.Response
}

// IsTerminal reports whether this event fixes the request's outcome.
func (ev Event) IsTerminal() bool { return ev.Response.GetResult() != nil }

// Result returns the terminal outcome, or nil when this event is not one.
func (ev Event) Result() *wirepb.Result { return ev.Response.GetResult() }

// Log returns the non-terminal log response, or nil when this event is not
// one.
func (ev Event) Log() *wirepb.LogResponse { return ev.Response.GetLog() }

func resultEvent(code protocol.Code, message string) Event {
	return Event{Response: &wirepb.Response{Kind: &wirepb.Response_Result{
		Result: &wirepb.Result{Code: code, Message: message},
	}}}
}

// Originated is a handle on a request this endpoint originated and still has
// outstanding.
//
// Its lifetime is the request's, not the link's. The link outlives any
// request, a request's end is never inferred from the connection closing, and
// the connection closing fails every request still running on it -- a clean
// Close with code 1000 is never a request's success.
type Originated struct {
	key requestKey
	e   *Endpoint
	ch  chan Event

	mu       sync.Mutex
	finished bool
}

// Originate sends a request on this link and returns a handle over which the
// responder's non-terminal responses and its single terminal result arrive.
//
// id must be unique within the connection -- the namespace is shared with the
// peer, in both directions -- and must never be reused, including after the
// link that carried it is replaced. That is what makes a late message from a
// superseded link unambiguously stale. A fresh UUID per logical request
// satisfies this.
func (e *Endpoint) Originate(id string, req *wirepb.Request) (*Originated, error) {
	key := requestKey(id)

	data, err := protocol.EncodeRequest(id, req)
	if err != nil {
		return nil, fmt.Errorf("composing request %s: %w", key, err)
	}

	o := &Originated{key: key, e: e, ch: make(chan Event, OriginatedQueueCapacity)}

	// Registration AND outbound handoff are both under e.mu so the request
	// is either fully admitted (registered + enqueued) or not visible at all.
	// Without this, teardown could snapshot originated after registration but
	// before enqueue, leaving the request's Events() channel open forever.
	e.mu.Lock()
	if e.refusing {
		e.mu.Unlock()
		return nil, fmt.Errorf("originating %s: endpoint is shutting down", key)
	}
	// The namespace is shared with the peer, so an identifier the peer is
	// already using for a request we are serving is as unusable as one of our
	// own. Checking both is what keeps a single key from ever naming two
	// requests at once.
	if _, exists := e.originated[key]; exists {
		e.mu.Unlock()
		return nil, fmt.Errorf("originating %s: identifier is already outstanding", key)
	}
	if _, serving := e.active[key]; serving {
		e.mu.Unlock()
		return nil, fmt.Errorf("originating %s: identifier is already serving a peer request", key)
	}
	e.originated[key] = o
	// Enqueue under the lock. The channel send is non-blocking (select with
	// default in enqueue), so holding e.mu does not risk deadlock with the
	// writer or reader. The request opens this identifier's output queue, so
	// there is nothing ahead of it and no terminal slot to hold back.
	if err := e.enqueue(key, data, false); err != nil {
		delete(e.originated, key)
		e.mu.Unlock()
		return nil, fmt.Errorf("sending request %s: %w", key, err)
	}
	e.mu.Unlock()

	return o, nil
}

// Events yields this request's non-terminal events followed by exactly one
// terminal event, after which the channel is closed. A closed channel with no
// terminal event never happens: a request whose link ended is failed
// explicitly.
func (o *Originated) Events() <-chan Event { return o.ch }

// Cancel stops this one retrieval without disturbing the link or any
// sibling. WebSocket supplies no per-request cancellation of its own, so the
// explicit cancel message is the only mechanism that does this.
//
// The caller does not wait for the confirming result: the outcome is fixed
// and the resources released here, and the confirmation is cleanup
// accounting only.
func (o *Originated) Cancel(reason, message string) error {
	o.fail(protocol.CodeCancelled, message)
	return o.e.cancelOnLink(o.key, reason, message)
}

// offer hands one responder message to this request's queue. It is called
// from the reader and never waits.
//
// All channel sends are serialized under o.mu with the finished check, so a
// concurrent Cancel cannot close the channel between the check and the send.
func (o *Originated) offer(env *protocol.Envelope) {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		// Responses naming a request already completed are dropped
		// idempotently and counted. A late response never attaches.
		o.e.counters.DroppedUnknownPair.Add(1)
		return
	}

	if env.IsTerminal() {
		// In-order handoff: the result is enqueued behind this request's
		// pending content, never dispatched around it, and the reserved
		// terminal slot means it always fits.
		o.finished = true
		o.sendLocked(Event{Response: env.Response})
		o.mu.Unlock()
		o.retire()
		return
	}

	// Leave the terminal slot free for the outcome.
	if len(o.ch) >= cap(o.ch)-1 {
		// A full queue means this request's consumer is not keeping up. It
		// fails exactly one request, visibly: content is never silently
		// dropped and a request is never quietly shortened into a success.
		// The connection is not closed.
		o.finished = true
		o.sendLocked(resultEvent(protocol.CodeRetrievalFailed, "consumer did not keep up"))
		o.mu.Unlock()
		o.retire()

		o.e.log.Warnf("Agent link: queue overrun on %s, failing that request", o.key)
		// The cancel is enqueued to the writer rather than sent from the
		// reader.
		if err := o.e.cancelOnLink(o.key, "RetrievalFailed", "queue overrun"); err != nil {
			o.e.log.Debugf("Agent link: could not cancel %s after overrun: %v", o.key, err)
		}
		return
	}

	o.sendLocked(Event{Response: env.Response})
	o.mu.Unlock()
}

// sendLocked sends one event to this request's channel. The caller must hold
// o.mu, which serializes all sends with the finished check and the channel
// close, preventing a send on a closed channel.
func (o *Originated) sendLocked(ev Event) {
	select {
	case o.ch <- ev:
	default:
		o.e.log.Errorf("Agent link: dropped an event for %s with no slot available", o.key)
	}
}

// fail fixes this request's outcome locally without waiting for the peer.
//
// The finished flag and the channel send are both under o.mu so a concurrent
// offer cannot send to a channel this method is about to close.
func (o *Originated) fail(code protocol.Code, message string) {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.finished = true
	o.sendLocked(resultEvent(code, message))
	o.mu.Unlock()
	o.retire()
}

// retire closes the event channel and retires the request from the endpoint.
// The finished flag has already been set under o.mu, so no further send can
// reach the channel.
func (o *Originated) retire() {
	close(o.ch)

	o.e.mu.Lock()
	delete(o.e.originated, o.key)
	o.e.completed.add(o.key)
	o.e.mu.Unlock()
	o.e.out.retire(o.key)
}

// cancelOnLink enqueues a cancel for one request. It never closes the
// connection and never disturbs a sibling.
//
// The shutdown cutoff applies to a cancel as it does to any other outbound
// message: one enqueued after the writer barrier would sit behind the Close
// frame and never be sent. Refusing it costs only the peer's cleanup
// notice, because the caller has already fixed this request's outcome
// locally before reaching here -- the local completion does not depend on
// the cancel being delivered.
//
// It goes to the control queue rather than to the request's own: a cancel is
// how a request that is producing faster than its consumer reads is stopped,
// so queueing it behind that request's own backlog is the one place it could
// not do its job. The request's reserved slot is what guarantees it a place.
//
// A refusal here is link-scoped and the caller treats it as one.
func (e *Endpoint) cancelOnLink(key requestKey, reason, message string) error {
	data, err := protocol.EncodeCancel(string(key), reason, message)
	if err != nil {
		return fmt.Errorf("composing cancel for %s: %w", key, err)
	}
	e.mu.Lock()
	if e.draining {
		e.mu.Unlock()
		return errLinkClosed
	}
	select {
	case <-e.linkCtx.Done():
		e.mu.Unlock()
		return errLinkClosed
	default:
	}
	err = e.out.offerControl(key, data, protocol.ControlQueueCapacity)
	e.mu.Unlock()
	if err != nil {
		if errors.Is(err, errControlQueueFull) {
			// Exhaustion of the control path is the escalation it is labelled
			// as: there is nowhere safe to shed a cancel to, so the link ends
			// and every request on it fails explicitly rather than one
			// request being left running on a device nobody is reading from.
			e.log.Errorf("Agent link: control queue exhausted cancelling %s, failing the link", key)
			e.failLink(websocket.CloseInternalServerErr, "control queue exhausted")
		}
		return err
	}
	return nil
}
