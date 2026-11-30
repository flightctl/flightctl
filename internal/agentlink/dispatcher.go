package agentlink

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// Dispatcher starts logical requests on behalf of a caller this replica is
// serving, wherever the device's link happens to be terminated.
//
// Which replica that is decides the path and nothing else: the caller sees
// the same ordered records and the same terminal record either way. When this
// process holds the link the request goes straight onto it, with no Redis hop
// and no KV state at all; otherwise it is forwarded to the replica that does,
// and the records come back through that request's response key.
type Dispatcher struct {
	kv        kvstore.KVStore
	registry  *Registry
	holder    *Holder
	state     stateStore
	replicaID string
	log       logrus.FieldLogger
}

// NewDispatcher returns the serving-side dispatcher for one replica.
// replicaID must be the identifier this replica's links are registered under.
func NewDispatcher(kv kvstore.KVStore, registry *Registry, holder *Holder, replicaID string, log logrus.FieldLogger) *Dispatcher {
	return &Dispatcher{
		kv:        kv,
		registry:  registry,
		holder:    holder,
		state:     stateStore{kv: kv},
		replicaID: replicaID,
		log:       log,
	}
}

// Session is a started request and the ordered records it produces.
type Session struct {
	// RequestID is this request's service-wide unique identifier. It is the
	// envelope id on the link, the response-key component, and the unit of
	// cancellation and cleanup. It is never reused.
	RequestID string
	// Local reports whether the request was served without a forwarding hop.
	Local bool

	records chan Record
	cancel  context.CancelFunc
	done    chan struct{}
}

// Records yields this request's content records followed by exactly one
// terminal record, after which the channel is closed.
//
// A closed channel with no terminal record never happens. Every way a request
// can end -- the agent's own result, owner loss, cancellation, the link
// breaking -- produces a terminal record first, because a caller that was
// told nothing cannot tell a complete retrieval from a truncated one.
func (s *Session) Records() <-chan Record { return s.records }

// Close abandons the request and releases what this replica holds for it.
//
// It does not wait for the peer's confirmation: the outcome is fixed here and
// the confirmation is cleanup accounting.
func (s *Session) Close() {
	s.cancel()
	<-s.done
}

// Submit starts one logical request for a device and returns its session.
//
// It returns an error only when nothing was started. Once a session exists
// the request's outcome arrives as its terminal record, never as a second
// error from here.
func (d *Dispatcher) Submit(ctx context.Context, orgID uuid.UUID, deviceName, method string, params json.RawMessage, trace map[string]string) (*Session, error) {
	// One identifier, allocated once, used everywhere and never reused. A
	// re-delivery or a re-resolution reuses it verbatim; that is what makes a
	// late record naming an old identifier unambiguously stale.
	requestID := uuid.NewString()
	logger := d.log.WithField("device", deviceName).WithField("requestId", requestID)

	deadline := time.Now().Add(AcceptanceBudget)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		registration, err := d.registry.Resolve(ctx, orgID, deviceName)
		if err != nil {
			return nil, err
		}

		if registration == nil {
			// The reconnect gap. A retrieval arriving while a broken link is
			// being redialled waits for a registration rather than failing
			// at once, bounded by the same acceptance budget and not by a
			// second timer of its own.
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%w: %s", ErrDeviceUnreachable, deviceName)
			}
			if !sleepCtx(ctx, ResolvePollInterval) {
				return nil, ctx.Err()
			}
			continue
		}

		if registration.ReplicaID == d.replicaID {
			if endpoint, held := d.holder.Lookup(orgID, deviceName, registration.LinkID); held {
				return d.submitLocal(ctx, requestID, endpoint, method, params, trace, logger)
			}
			// Registered to this replica but not held here: the registration
			// is stale, left by a connection this process no longer has.
			// Waiting lets it expire or be replaced, which is the same wait
			// the reconnect gap already gets.
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%w: %s", ErrDeviceUnreachable, deviceName)
			}
			if !sleepCtx(ctx, ResolvePollInterval) {
				return nil, ctx.Err()
			}
			continue
		}

		session, refused, err := d.submitForwarded(ctx, requestID, orgID, deviceName, registration, method, params, trace, deadline, logger)
		if err != nil {
			return nil, err
		}
		if refused {
			// A proven pre-accept refusal: the owner did not claim the
			// request and wrote nothing to any link, so resolving again
			// cannot produce a second retrieval. This is one of only two
			// cases where that is true.
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%w: %s", ErrDeviceUnreachable, deviceName)
			}
			// Wait before trying again. A refusal usually means the device's
			// registration has not caught up yet, so an immediate retry
			// refuses again -- and retrying as fast as the round trip allows
			// would publish thousands of entries to the owner's shared
			// stream inside one budget, which is how one unlucky request
			// denies service to every other device that replica holds.
			if !sleepCtx(ctx, ResolvePollInterval) {
				return nil, ctx.Err()
			}
			continue
		}
		return session, nil
	}
}

// submitLocal starts a request on a link this process holds.
//
// There is no KV state here at all: the serving replica is the owner, no
// forwarding stream can deliver this request twice, and the caller's own
// context is the liveness signal. The in-process equivalents of the claim
// phase are the endpoint's own identifier bookkeeping, which refuses an
// identifier already outstanding.
func (d *Dispatcher) submitLocal(ctx context.Context, requestID string, endpoint *link.Endpoint, method string, params json.RawMessage, trace map[string]string, logger logrus.FieldLogger) (*Session, error) {
	originated, err := endpoint.Originate(requestID, method, params, trace)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRetrievalFailed, err)
	}
	logger.Debugf("Agent link: serving request on a locally held link")

	sessionCtx, cancel := context.WithCancel(ctx)
	s := &Session{
		RequestID: requestID,
		Local:     true,
		records:   make(chan Record, 1),
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	go func() {
		defer close(s.done)
		defer close(s.records)
		d.pumpLocal(sessionCtx, s, originated)
	}()

	return s, nil
}

func (d *Dispatcher) pumpLocal(ctx context.Context, s *Session, originated *link.Originated) {
	for {
		select {
		case ev, ok := <-originated.Events():
			if !ok {
				return
			}
			if ev.Kind == protocol.KindResult {
				s.emit(ctx, Record{Kind: RecordResult, Status: ev.Status})
				return
			}
			payload, err := ev.Payload.Encode()
			if err != nil {
				d.log.Errorf("Agent link: could not encode payload for %s: %v", s.RequestID, err)
				s.emit(ctx, terminal(protocol.ReasonRetrievalFailed, "payload could not be encoded"))
				return
			}
			s.emit(ctx, Record{Kind: RecordData, Payload: payload})

		case <-ctx.Done():
			// The caller is gone. The retrieval is cancelled on the link so
			// the agent stops its source; siblings are untouched.
			if err := originated.Cancel(protocol.ReasonCancelled, "caller is no longer present"); err != nil {
				d.log.Debugf("Agent link: could not cancel %s: %v", s.RequestID, err)
			}
			return
		}
	}
}

// submitForwarded publishes a request to its owner and reads the response key
// back. It reports refused when the owner proved it did not claim the request.
func (d *Dispatcher) submitForwarded(
	ctx context.Context,
	requestID string,
	orgID uuid.UUID,
	deviceName string,
	registration *Registration,
	method string,
	params json.RawMessage,
	trace map[string]string,
	deadline time.Time,
	logger logrus.FieldLogger,
) (*Session, bool, error) {
	// The state exists before anything is forwarded, so a delivery can never
	// find it absent and read that as permission to start.
	if err := d.state.createPending(ctx, RequestState{
		Phase:            PhasePending,
		RequestID:        requestID,
		OrgID:            orgID.String(),
		DeviceName:       deviceName,
		ServingReplicaID: d.replicaID,
	}); err != nil {
		return nil, false, err
	}

	forwarded, err := ForwardedRequest{
		RequestID:        requestID,
		OrgID:            orgID,
		DeviceName:       deviceName,
		LinkID:           registration.LinkID,
		ServingReplicaID: d.replicaID,
		Method:           method,
		Params:           params,
		Trace:            trace,
	}.encode()
	if err != nil {
		d.releaseState(ctx, requestID)
		return nil, false, err
	}

	_, accepted, err := d.kv.StreamAddBounded(ctx, requestStreamKey(registration.ReplicaID), forwarded, RequestStreamCapacity)
	if err != nil {
		d.releaseState(ctx, requestID)
		return nil, false, fmt.Errorf("forwarding request %s: %w", requestID, err)
	}
	if !accepted {
		// Rejected at publication, before the request was accepted. Nothing
		// was started, so this fails visibly rather than being trimmed into
		// a request that silently never runs.
		d.releaseState(ctx, requestID)
		return nil, false, fmt.Errorf("%w: %s", ErrOverloaded, registration.ReplicaID)
	}

	key := responseKey(orgID, deviceName, requestID)
	logger.Debugf("Agent link: forwarded request to replica %s", registration.ReplicaID)

	// Wait for the owner to say what it did with the request. Reading the
	// acceptance record is what stops this budget -- not the dispatch lookup
	// having succeeded, and not the first content record, which for a quiet
	// follow may never come.
	cursor := "0"
	for {
		if ctx.Err() != nil {
			d.releaseState(ctx, requestID)
			return nil, false, ctx.Err()
		}

		entries, err := d.kv.StreamRead(ctx, key, cursor, ResponseReadBlock, 0)
		if err != nil {
			d.releaseState(ctx, requestID)
			return nil, false, fmt.Errorf("%w: reading response for %s: %w", ErrRetrievalFailed, requestID, err)
		}

		for _, entry := range entries {
			cursor = entry.ID
			record, err := decodeRecord(entry.Value)
			if err != nil {
				logger.Warnf("Agent link: dropping malformed response record: %v", err)
				continue
			}
			switch record.Kind {
			case RecordAccepted:
				return d.startForwardedSession(ctx, requestID, orgID, deviceName, key, cursor), false, nil
			case RecordRefused:
				// Proven pre-accept refusal. The state is released because
				// the next attempt creates its own, under the same
				// requestId.
				d.releaseState(ctx, requestID)
				// The response key goes too. The next attempt reuses this
				// requestId and so reads the same key from its beginning; a
				// refusal left lying there would be read as this attempt's
				// answer and refuse it before any owner had seen it, which
				// is a request that can never succeed however many times it
				// is retried. The owner wrote nothing to any link, so there
				// is nothing on this key worth keeping.
				if err := d.kv.Delete(ctx, key); err != nil {
					d.log.Debugf("Agent link: could not clear refused response key for %s: %v", requestID, err)
				}
				logger.Debugf("Agent link: owner refused before accepting: %s", record.Message)
				return nil, true, nil
			default:
				// A content or terminal record before the acceptance record
				// should not happen, but it proves acceptance just as well:
				// the owner only writes to this key after winning the claim.
				return d.startForwardedSession(ctx, requestID, orgID, deviceName, key, entry.ID), false, nil
			}
		}

		if time.Now().After(deadline) {
			// Submitted, with no acceptance observed. The missing record does
			// not prove the request was never claimed, so it is not resolved
			// onto another owner -- absence of evidence is not evidence of
			// non-acceptance.
			d.releaseState(ctx, requestID)
			return nil, false, fmt.Errorf("%w: %s", ErrDeviceTimeout, deviceName)
		}
	}
}

// startForwardedSession begins reading a claimed request's records.
func (d *Dispatcher) startForwardedSession(ctx context.Context, requestID string, orgID uuid.UUID, deviceName, key, cursor string) *Session {
	sessionCtx, cancel := context.WithCancel(ctx)
	s := &Session{
		RequestID: requestID,
		records:   make(chan Record, 1),
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	go func() {
		defer close(s.done)
		defer close(s.records)
		d.pumpForwarded(sessionCtx, s, orgID, deviceName, key, cursor)
		// Removing the state is how the owner learns no reader remains, and
		// it is deliberately the last thing that happens: doing it earlier
		// would let the owner cancel a request still being drained.
		d.releaseState(context.WithoutCancel(sessionCtx), requestID)
	}()

	return s
}

func (d *Dispatcher) pumpForwarded(ctx context.Context, s *Session, orgID uuid.UUID, deviceName, key, cursor string) {
	renew := time.NewTicker(RequestStateRenewInterval)
	defer renew.Stop()
	ownerCheck := time.NewTicker(OwnerCheckInterval)
	defer ownerCheck.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-renew.C:
			// Renewed on a timer rather than on traffic, so a healthy but
			// quiet follow keeps its caller state alive.
			if err := d.state.renew(ctx, s.RequestID); err != nil {
				d.log.Debugf("Agent link: %v", err)
			}
			continue
		case <-ownerCheck.C:
			present, err := d.kv.Exists(ctx, key)
			if err != nil {
				d.log.Debugf("Agent link: could not check response key for %s: %v", s.RequestID, err)
				continue
			}
			if !present {
				// The owner stopped refreshing. That lapse -- not a dispatch
				// registration moving, which is not owner death -- is what
				// owner loss looks like from here. A claimed request may
				// already be running on an agent this replica can no longer
				// observe, so it fails and is never re-resolved.
				s.emit(ctx, terminal(protocol.ReasonRetrievalFailed, "owner stopped refreshing the response"))
				return
			}
			continue
		default:
		}

		entries, err := d.kv.StreamRead(ctx, key, cursor, ResponseReadBlock, 0)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.emit(ctx, terminal(protocol.ReasonRetrievalFailed, "response could not be read"))
			return
		}

		for _, entry := range entries {
			cursor = entry.ID
			record, err := decodeRecord(entry.Value)
			if err != nil {
				d.log.Warnf("Agent link: dropping malformed response record: %v", err)
				continue
			}
			if record.Kind == RecordAccepted || record.Kind == RecordRefused {
				// Internal plumbing between replicas. It is never rendered
				// as a content record to the caller.
				continue
			}
			if !s.emit(ctx, *record) {
				return
			}
			if record.Terminal() {
				return
			}
		}
	}
}

// emit hands one record to the caller. It reports whether the session may
// continue.
func (s *Session) emit(ctx context.Context, rec Record) bool {
	select {
	case s.records <- rec:
		return true
	case <-ctx.Done():
		return false
	}
}

func (d *Dispatcher) releaseState(ctx context.Context, requestID string) {
	if err := d.state.release(ctx, requestID); err != nil {
		d.log.Debugf("Agent link: %v", err)
	}
}

func terminal(reason, message string) Record {
	return Record{Kind: RecordResult, Status: &protocol.Status{Reason: reason, Message: message}}
}
