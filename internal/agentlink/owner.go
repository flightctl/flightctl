package agentlink

import (
	"context"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/sirupsen/logrus"
)

// Owner serves the requests forwarded to this replica for the links it holds.
//
// It is the half of dispatch that runs where the connection terminates. Its
// duty for each forwarded request is a fixed order: win the claim, record the
// acceptance, send on the link, then publish that request's records and its
// terminal record. Nothing is released early -- in particular a request's
// queue is never freed before its preceding records and its terminal record
// have been published, because freeing it first is how a terminal record gets
// lost.
type Owner struct {
	kv        kvstore.KVStore
	holder    *Holder
	state     stateStore
	replicaID string
	log       logrus.FieldLogger

	// lastID is the stream cursor, and it is always a concrete entry id once
	// consuming has begun.
	//
	// It is deliberately never left as "$". That means "entries added after
	// this read call", so using it as a standing cursor silently drops
	// anything published between one read returning and the next starting --
	// a request lost with no record anywhere, which the caller could only
	// observe as an acceptance that never came. The baseline is resolved once
	// instead, and every read after it resumes exactly where the last ended.
	lastID string

	// heartbeatInterval and orphanInterval are indirected so tests need not
	// wait a real tick. Production always uses the constants.
	heartbeatInterval time.Duration
	orphanInterval    time.Duration

	wg sync.WaitGroup
}

// NewOwner returns the owner-side dispatcher for one replica. replicaID must
// be the same identifier the registry registers links under.
func NewOwner(kv kvstore.KVStore, holder *Holder, replicaID string, log logrus.FieldLogger) *Owner {
	return &Owner{
		kv:        kv,
		holder:    holder,
		state:     stateStore{kv: kv},
		replicaID: replicaID,
		log:       log,

		heartbeatInterval: ResponseHeartbeatInterval,
		orphanInterval:    OrphanCheckInterval,
	}
}

// streamStart is where an owner begins consuming: the beginning of the
// stream, every time.
//
// Resolving a baseline to the stream's current tail at startup would look
// tidier and is wrong, because resolving it is not atomic with starting to
// read: an entry published in that window lands at or before the baseline and
// is skipped, which loses a request with no record of it anywhere. Starting at
// the beginning cannot lose one. What makes that affordable is that entries
// are deleted once consumed, so the backlog an owner replays after a restart
// is only work genuinely not done yet -- and replaying a request that was
// already started is harmless anyway, because the claim phase refuses it.
const streamStart = "0-0"

// Run consumes this replica's inbound request stream until ctx is cancelled.
//
// It returns only when every request it started has finished publishing,
// because a request whose owner stopped mid-stream leaves a reader waiting on
// a terminal record that will never come.
func (o *Owner) Run(ctx context.Context) error {
	key := requestStreamKey(o.replicaID)
	o.log.Infof("Agent link: owner consuming %s", key)

	defer o.wg.Wait()

	o.lastID = streamStart

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		entries, err := o.kv.StreamRead(ctx, key, o.lastID, ResponseReadBlock, 0)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A failed read is not a reason to stop consuming: the requests
			// already running are unaffected, and the next read may succeed.
			o.log.Warnf("Agent link: failed reading request stream: %v", err)
			if !sleepCtx(ctx, ResolvePollInterval) {
				return ctx.Err()
			}
			continue
		}

		ids := make([]string, 0, len(entries))
		for _, entry := range entries {
			o.lastID = entry.ID
			ids = append(ids, entry.ID)

			req, err := decodeForwardedRequest(entry.Value)
			if err != nil {
				// An undecodable entry names no request, so there is nobody
				// to report it to. It is logged and dropped.
				o.log.Warnf("Agent link: dropping malformed forwarded request: %v", err)
				continue
			}
			o.start(ctx, req)
		}

		// Reclaim the capacity of the work just taken on. A failure here
		// only risks redelivery, which the claim phase already refuses, so
		// it is not worth failing the batch over.
		if err := o.kv.StreamDelete(context.WithoutCancel(ctx), key, ids...); err != nil {
			o.log.Warnf("Agent link: failed reclaiming consumed request entries: %v", err)
		}
	}
}

// start runs one forwarded request through the claim and, if it wins, onto
// the link.
func (o *Owner) start(ctx context.Context, req *ForwardedRequest) {
	logger := o.log.WithField("device", req.DeviceName).WithField("requestId", req.RequestID)

	endpoint, held := o.holder.Lookup(req.OrgID, req.DeviceName, req.LinkID)
	if !held {
		// This replica does not hold the link the request was resolved for.
		// Nothing has been written to any link, which is the one refusal the
		// caller may act on by resolving again.
		o.refuse(ctx, req, "owner no longer holds the resolved link")
		logger.Debugf("Agent link: refusing forwarded request, link %s not held", req.LinkID)
		return
	}

	outcome, err := o.state.claim(ctx, req.RequestID, req.OrgID, req.DeviceName, o.replicaID, req.LinkID)
	if err != nil {
		// The claim could not be decided. Treating an undecided claim as a
		// win would risk a second start, so it is refused -- but as an
		// ambiguous refusal, not a proven pre-accept one, so no refusal
		// record is written and the caller fails rather than re-resolving.
		logger.Warnf("Agent link: could not decide claim: %v", err)
		return
	}

	switch outcome {
	case ClaimWon:
	case ClaimLinkLost:
		o.refuse(ctx, req, "owner no longer holds the resolved link")
		logger.Debugf("Agent link: claim refused, link %s no longer registered", req.LinkID)
		return
	case ClaimAlreadyHeld:
		// A duplicate delivery. The winner owns this request and this key,
		// so this delivery writes no request message and no record at all.
		logger.Debugf("Agent link: duplicate delivery lost the claim, writing nothing")
		return
	case ClaimStateGone:
		// No caller remains. Absence of the state is refusal, never
		// permission to start the request fresh.
		logger.Debugf("Agent link: claim refused, no caller state remains")
		return
	}

	// Having won the claim, record the acceptance before any content exists.
	// The reader is waiting on exactly this record to stop its budget, so it
	// must not wait on the first log line, which may be a long scan away or
	// may never come at all for a quiet follow.
	key := responseKey(req.OrgID, req.DeviceName, req.RequestID)
	accepted, err := Record{Kind: RecordAccepted}.encode()
	if err != nil {
		logger.Errorf("Agent link: %v", err)
		return
	}
	if _, err := o.kv.StreamAddWithTTL(ctx, key, accepted, ResponseTTL); err != nil {
		logger.Errorf("Agent link: failed writing acceptance record: %v", err)
		return
	}

	linkRequest, err := req.LinkRequest()
	if err != nil {
		// The claim is won and the forwarded request does not read back as
		// something the link can send. It is refused rather than forwarded
		// as a different request.
		logger.Warnf("Agent link: forwarded request is unreadable: %v", err)
		o.publishTerminal(ctx, req, key, protocol.CodeRetrievalFailed, "forwarded request could not be read")
		return
	}

	originated, err := endpoint.Originate(req.RequestID, linkRequest)
	if err != nil {
		// The claim is won and the send could not complete. This request
		// fails; it is never re-attempted elsewhere, because the caller
		// cannot tell a send that failed from one that arrived.
		logger.Warnf("Agent link: failed to send request on link: %v", err)
		o.publishTerminal(ctx, req, key, protocol.CodeRetrievalFailed, "request could not be sent on the link")
		return
	}

	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		o.pump(ctx, req, key, originated, logger)
	}()
}

// pump publishes one request's records, keeps its response key alive, and
// cancels it if its caller goes away.
func (o *Owner) pump(ctx context.Context, req *ForwardedRequest, key string, originated *link.Originated, logger logrus.FieldLogger) {
	heartbeat := time.NewTicker(o.heartbeatInterval)
	defer heartbeat.Stop()
	orphan := time.NewTicker(o.orphanInterval)
	defer orphan.Stop()

	// Publishing uses a context detached from the consumer loop's. Shutdown
	// must still be able to write the terminal record for a request already
	// running: a cancelled context here would strand the reader on a key
	// whose outcome never arrives.
	pubCtx := context.WithoutCancel(ctx)

	for {
		select {
		case ev, ok := <-originated.Events():
			if !ok {
				// The channel closes only after a result event, which the
				// case below has already published.
				return
			}
			if !o.publishEvent(pubCtx, req, key, ev, logger) {
				// No consumer remains for this request's output. Cancel it
				// on the link so the agent stops retrieving logs with no
				// reader to deliver them to.
				if err := originated.Cancel("Cancelled", "response publication stopped"); err != nil {
					logger.Debugf("Agent link: could not cancel request after publication failure: %v", err)
				}
				return
			}
			if ev.IsTerminal() {
				if err := o.state.close(pubCtx, req.RequestID); err != nil {
					logger.Debugf("Agent link: could not close request state: %v", err)
				}
				// The response key is deliberately left behind with its TTL
				// intact. The reader may be several records short of the
				// terminal one at this instant, and deleting the key now
				// would turn a complete retrieval into a truncated one.
				return
			}

		case <-heartbeat.C:
			// Driven by time and not by records, so a quiet follow keeps its
			// key alive exactly as a busy one does -- and a lapse means the
			// owner is gone rather than merely silent.
			if err := o.kv.SetExpire(pubCtx, key, ResponseTTL); err != nil {
				logger.Debugf("Agent link: failed refreshing response key: %v", err)
			}

		case <-orphan.C:
			alive, err := o.state.alive(pubCtx, req.RequestID)
			if err != nil {
				logger.Debugf("Agent link: could not check caller liveness: %v", err)
				continue
			}
			if !alive {
				// This one request's caller is gone. Its source is released
				// and its retrieval cancelled; the shared connection and the
				// device's other requests are untouched.
				logger.Debugf("Agent link: caller is gone, cancelling the request")
				if err := originated.Cancel("Cancelled", "caller is no longer present"); err != nil {
					logger.Debugf("Agent link: could not cancel request: %v", err)
				}
				return
			}

		case <-ctx.Done():
			// The owner is shutting down. The request fails visibly rather
			// than being left for a reader that would wait out its TTL.
			o.publishTerminal(pubCtx, req, key, protocol.CodeRetrievalFailed, "owner replica is shutting down")
			if err := originated.Cancel("Cancelled", "owner replica is shutting down"); err != nil {
				logger.Debugf("Agent link: could not cancel request on shutdown: %v", err)
			}
			return
		}
	}
}

// publishEvent writes one link event to the response key. It reports whether
// publishing may continue.
func (o *Owner) publishEvent(ctx context.Context, req *ForwardedRequest, key string, ev link.Event, logger logrus.FieldLogger) bool {
	var rec Record
	if ev.IsTerminal() {
		rec = Record{Kind: RecordResult,
			Status: NewStatus(ev.Result().GetCode(), ev.Result().GetMessage())}
	} else {
		payload, err := EncodeLinkResponse(ev.Response)
		if err != nil {
			logger.Errorf("Agent link: could not re-encode response: %v", err)
			return false
		}
		rec = Record{Kind: RecordData, Payload: payload}
	}

	raw, err := rec.encode()
	if err != nil {
		logger.Errorf("Agent link: %v", err)
		return false
	}

	_, existed, err := o.kv.StreamAppendIfExists(ctx, key, raw, ResponseTTL)
	if err != nil {
		logger.Warnf("Agent link: failed publishing %s record: %v", rec.Kind, err)
		return false
	}
	if !existed {
		// The key has been released or has expired, so no reader remains for
		// it. Appending would recreate a stream nobody reads and, because
		// every append refreshes the TTL, one that need never expire.
		logger.Debugf("Agent link: response key is gone, stopping publication")
		return false
	}
	return true
}

// publishTerminal writes a terminal record for a request whose outcome this
// replica had to fix itself, and closes its phase.
func (o *Owner) publishTerminal(ctx context.Context, req *ForwardedRequest, key string, code protocol.Code, message string) {
	raw, err := Record{Kind: RecordResult, Status: NewStatus(code, message)}.encode()
	if err != nil {
		o.log.Errorf("Agent link: %v", err)
		return
	}
	if _, _, err := o.kv.StreamAppendIfExists(ctx, key, raw, ResponseTTL); err != nil {
		o.log.Warnf("Agent link: failed publishing terminal record for %s: %v", req.RequestID, err)
	}
	if err := o.state.close(ctx, req.RequestID); err != nil {
		o.log.Debugf("Agent link: could not close request state for %s: %v", req.RequestID, err)
	}
}

// refuse reports a refusal the owner can prove happened before acceptance:
// nothing was claimed and nothing was written to any link, so the caller may
// resolve again.
func (o *Owner) refuse(ctx context.Context, req *ForwardedRequest, message string) {
	// A refusal is a report to a caller. When no caller state remains there
	// is nobody to report to, and writing the record anyway would create a
	// response key, with a TTL, that nothing will ever read -- which is
	// exactly what replaying a stale backlog after a restart would do.
	alive, err := o.state.alive(ctx, req.RequestID)
	if err != nil {
		o.log.Debugf("Agent link: could not check caller liveness for %s: %v", req.RequestID, err)
		return
	}
	if !alive {
		return
	}

	raw, err := Record{Kind: RecordRefused, Message: message}.encode()
	if err != nil {
		o.log.Errorf("Agent link: %v", err)
		return
	}
	key := responseKey(req.OrgID, req.DeviceName, req.RequestID)
	if _, err := o.kv.StreamAddWithTTL(ctx, key, raw, ResponseTTL); err != nil {
		o.log.Warnf("Agent link: failed publishing refusal for %s: %v", req.RequestID, err)
	}
}

// sleepCtx waits for d and reports whether it completed rather than being
// cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
