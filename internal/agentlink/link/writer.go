package link

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/gorilla/websocket"
)

// errLinkClosed is returned once the link has ended.
var errLinkClosed = errors.New("link: closed")

// runWriter is the one dedicated writer for the life of the link. The library
// supports exactly one concurrent reader and one concurrent writer, which is
// why this structure is mandatory rather than stylistic. Control frames are
// issued through WriteControl without coordinating with it.
//
// It takes one message per turn from each request with output pending, so a
// high-volume retrieval cannot starve a low-volume sibling indefinitely.
// Within a single request output keeps its order, absolutely: a terminal
// result never overtakes content that request already queued.
func (e *Endpoint) runWriter() {
	for {
		msg, ok := e.out.take()
		if !ok {
			select {
			case <-e.linkCtx.Done():
				return
			case <-e.out.wake:
			}
			continue
		}

		// A finite write deadline so a wedged peer cannot block the writer
		// forever.
		err := e.ws.SetWriteDeadline(time.Now().Add(protocol.WriteTimeout))
		if err == nil {
			err = e.ws.WriteMessage(websocket.BinaryMessage, msg.data)
		}
		e.out.written()
		if err != nil {
			// A timed-out write poisons the connection -- the library is
			// explicit that after a write has timed out the state is corrupt
			// and all future writes fail. So this is link-scoped: the
			// connection is closed and every request on it fails explicitly.
			// It is never claimed that only the request whose message was in
			// flight is affected.
			e.log.Debugf("Agent link: write failed, failing the link: %v", err)
			e.failLink(websocket.CloseInternalServerErr, "write fault")
			return
		}
	}
}

// enqueue offers one message to a request's output queue without waiting.
//
// Content leaves the terminal slot free so the request can always report its
// own outcome; a message that is itself an outcome, a refusal or an outgoing
// request may use it.
func (e *Endpoint) enqueue(key requestKey, data []byte, leaveTerminalSlot bool) error {
	select {
	case <-e.linkCtx.Done():
		return errLinkClosed
	default:
	}
	return e.out.offer(key, data, protocol.RequestOutputQueueCapacity, leaveTerminalSlot)
}

// enqueueBlocking offers content and, if that request's queue is full, waits
// for room rather than failing.
//
// This is the agent-side mirror of the service's bounded per-request queue,
// and the waiting is the point: a worker whose output cannot be accepted
// stops reading its source instead of accumulating it. It runs on the
// request's own goroutine, never the reader's, so nothing else on the link is
// held up by it. The wait ends when room appears, when this request is
// cancelled, or when the link does -- a wedged socket trips the writer's
// deadline, which fails the link and releases every waiter here.
func (e *Endpoint) enqueueBlocking(ctx context.Context, key requestKey, st *requestState, data []byte) error {
	for {
		// Read the progress signal before offering, so a slot freed between
		// the failed offer and the wait is not missed.
		progress := e.out.progressSignal()

		// The draining and resultSent checks and the offer are under e.mu, so
		// Data cannot land after the writer barrier or after a committed
		// Result. The offer never waits; only the wait below is outside it.
		e.mu.Lock()
		var err error
		switch {
		case st.resultSent.Load():
			err = errOutcomeFixed
		case e.draining:
			err = errLinkClosed
		default:
			err = e.enqueue(key, data, true)
		}
		e.mu.Unlock()
		if !errors.Is(err, errWriteQueueFull) {
			return err
		}

		select {
		case <-progress:
		case <-ctx.Done():
			return ctx.Err()
		case <-e.linkCtx.Done():
			return errLinkClosed
		}
	}
}

// admitResultLocked composes a terminal result, admits it to the writer
// queue and retires its identifier, as one step with whatever decision the
// caller has just taken. e.mu must be held, and the caller must pass the
// returned error to reportResultAdmission after unlocking.
//
// This is the linearization point for a refusal. finishShutdown sets
// draining under this same mutex before it queues the writer barrier, so
// exactly one of two things is true of every refusal:
//
//   - draining is false here: the result is queued strictly ahead of the
//     barrier and the identifier is retired with it. The peer is answered.
//   - draining is true here: the request is already past the cutoff and is
//     dropped, leaving its identifier unconsumed.
//
// There is no interleaving in between, because the caller's decision and
// this admission share one critical section. A refusal chosen before the
// cutoff can no longer be lost to a draining flag set just after the choice.
//
// Encoding happens here, under the lock. A result is bounded by
// construction -- a fixed code, a message truncated to
// MaxStatusMessageLen and an identifier bounded by MaxIDLen -- so this is a
// bounded CPU step. The lock is never held across I/O, a close or a wait:
// enqueue is a non-blocking send, and failing the link happens in
// reportResultAdmission after the caller unlocks.
func (e *Endpoint) admitResultLocked(key requestKey, code protocol.Code, message string) error {
	if e.draining {
		// Past the cutoff: dropped rather than queued behind the barrier,
		// and the identifier is left for a replacement link to reuse.
		return errLinkClosed
	}
	data, err := protocol.EncodeResult(string(key), code, message)
	if err != nil {
		return fmt.Errorf("composing result for %s: %w", key, err)
	}
	if err := e.enqueue(key, data, false); err != nil {
		return err
	}
	e.completed.add(key)
	return nil
}

// reportResultAdmission handles whatever admitResultLocked reported. It must
// be called without e.mu held, because failing the link writes a control
// frame and closes the connection.
//
// A terminal result that could not be enqueued before the cutoff means the
// link cannot fulfil its one-result-each contract, so the link is failed
// rather than leaving the peer waiting on an open connection. A result
// refused because the link is already closing is not an error of its own:
// the Close frame is already on its way.
func (e *Endpoint) reportResultAdmission(key requestKey, err error) {
	if err == nil {
		e.out.retire(key)
		return
	}
	e.log.Debugf("Agent link: cannot send result for %s: %v", key, err)
	if errors.Is(err, errWriteQueueFull) {
		e.failLink(websocket.CloseInternalServerErr, "cannot deliver terminal result")
	}
}

// sendResultOnce fixes a worker-owned request's outcome, honouring the
// one-result-each rule.
//
// The result is encoded before the terminal flag is committed, so an
// encoding failure does not consume the one-shot and finishRequest can
// still send the fallback.
//
// The draining check, the CAS and the enqueue are all serialized under
// e.mu so the terminal result is either (a) committed and queued ahead
// of the writer barrier, or (b) rejected without committing, leaving
// finishRequest to send the fallback. A late outcome after the cutoff
// returns errLinkClosed without calling failLink — the scheduled drain
// already sends the Close frame and closing early could overtake queued
// valid results.
//
// A genuine pre-cutoff full queue is an observable failure: the link is
// failed immediately because the one-result-each contract is broken.
func (e *Endpoint) sendResultOnce(key requestKey, st *requestState, code protocol.Code, message string) error {
	data, err := protocol.EncodeResult(string(key), code, message)
	if err != nil {
		return fmt.Errorf("composing result for %s: %w", key, err)
	}

	e.mu.Lock()
	if e.draining {
		e.mu.Unlock()
		// After cutoff: the connection is closing; don't commit the
		// one-shot or send a Close that races the scheduled drain.
		return errLinkClosed
	}
	if !st.resultSent.CompareAndSwap(false, true) {
		e.mu.Unlock()
		return nil
	}
	// The outcome takes the slot held back for it, so a request whose queue
	// filled with content can still say how it ended.
	enqErr := e.enqueue(key, data, false)
	e.mu.Unlock()

	if enqErr != nil {
		e.log.Debugf("Agent link: committed terminal result for %s could not be enqueued: %v", key, enqErr)
		if errors.Is(enqErr, errWriteQueueFull) {
			e.failLink(websocket.CloseInternalServerErr, "cannot deliver terminal result")
		}
		return enqErr
	}
	return nil
}

// pongObservation is one Pong the reader saw: which Ping it echoed, and
// when it arrived. Both are needed. The nonce is what tells a reply to the
// current Ping from a stale, duplicated or unsolicited one, and the arrival
// time is what tells a reply that came back inside its window from one that
// came back after the deadline had already passed.
type pongObservation struct {
	nonce uint64
	at    time.Time
}

// encodePingNonce renders a Ping nonce as its 8-byte payload. RFC 6455
// requires a Pong to carry the Ping's application data back unchanged, so
// the echo identifies which Ping was answered. The payload is far inside
// the 125-byte control-frame limit and uses nothing but a standard Ping.
func encodePingNonce(nonce uint64) []byte {
	payload := make([]byte, 8)
	binary.BigEndian.PutUint64(payload, nonce)
	return payload
}

// decodePingNonce reads a nonce back out of an echoed payload. Anything
// that is not one of our payloads decodes to zero, which matches no live
// Ping, so a peer that echoes nothing or echoes something else never
// satisfies a wait.
func decodePingNonce(appData string) uint64 {
	if len(appData) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64([]byte(appData))
}

// recordPong stores the most recent observation without ever blocking the
// reader. The queue is depth one, so a previous observation is displaced
// rather than keeping this one out: the matching reply must not be lost
// behind a stale one that happened to arrive first.
func (e *Endpoint) recordPong(obs pongObservation) {
	for {
		select {
		case e.pongCh <- obs:
			return
		default:
		}
		select {
		case <-e.pongCh:
		default:
			// Drained by the supervisor in between; try to store again.
		}
	}
}

// pongAnswered reports whether the outstanding Ping has been answered,
// consuming the observation it accepts.
//
// This is the single decision both keepalive paths take, so they cannot
// disagree:
//
//   - the nonce must be the live Ping's, so a stale reply to an earlier
//     Ping, a duplicate, and an unsolicited Pong carrying no payload of
//     ours are all rejected;
//   - the reply must have arrived no earlier than the moment the Ping
//     started going out, and no later than pongWait after it. A reply that
//     came back while WriteControl was still returning is therefore kept,
//     and one that arrived after the deadline had passed is not accepted
//     merely because the supervisor was late to look.
//
// A rejected observation is discarded, not put back: it can never become
// valid later.
func (e *Endpoint) pongMatches(obs pongObservation, expected uint64, sentAt time.Time) bool {
	if obs.nonce != expected {
		return false
	}
	if obs.at.Before(sentAt) {
		return false
	}
	return obs.at.Sub(sentAt) <= e.pongWait
}

// pongAnswered takes whatever reply has been recorded, if any, and judges
// it with pongMatches.
func (e *Endpoint) pongAnswered(expected uint64, sentAt time.Time) bool {
	select {
	case obs := <-e.pongCh:
		return e.pongMatches(obs, expected, sentAt)
	default:
		return false
	}
}

// runSupervisor is the one timer-driven goroutine per link that owns
// liveness. A reader blocked in ReadMessage observes what arrives; it cannot
// observe a Pong that never does, so the keepalive needs an actor of its own.
func (e *Endpoint) runSupervisor() {
	pingTicker := time.NewTicker(e.pingInterval)
	defer pingTicker.Stop()

	pongTimer := time.NewTimer(e.pongWait)
	if !pongTimer.Stop() {
		<-pongTimer.C
	}
	defer pongTimer.Stop()

	var (
		awaitingPong bool
		nonce        uint64
		sentAt       time.Time
	)

	stopPongTimer := func() {
		if !pongTimer.Stop() {
			select {
			case <-pongTimer.C:
			default:
			}
		}
	}

	for {
		select {
		case <-e.linkCtx.Done():
			return

		case <-pingTicker.C:
			// A Ping sent while a wait is already outstanding is a
			// retransmission of that wait's Ping, and carries the same
			// nonce so a reply to either copy answers it. A new nonce is
			// taken only when a new wait is about to begin.
			if !awaitingPong {
				nonce++
			}
			// The window opens where the Ping starts going out, not where
			// WriteControl returns. A peer that replies while the write is
			// still completing has answered this Ping, and its reply has to
			// be kept rather than treated as predating the wait.
			startedAt := time.Now()
			deadline := startedAt.Add(protocol.ControlWriteTimeout)
			if err := e.ws.WriteControl(websocket.PingMessage, encodePingNonce(nonce), deadline); err != nil {
				// A failed or timed-out control write is a socket fault, not
				// a missing Pong, and fails the link at once.
				e.log.Debugf("Agent link: ping write failed, failing the link: %v", err)
				e.failLink(websocket.CloseInternalServerErr, "ping write failed")
				return
			}
			// The Pong-wait is armed from the successful return of that
			// WriteControl, never from a merely queued Ping.
			if !awaitingPong {
				sentAt = startedAt
				pongTimer.Reset(e.pongWait)
				awaitingPong = true
			}
			// A reply may already have been recorded during the write.
			if awaitingPong && e.pongAnswered(nonce, sentAt) {
				stopPongTimer()
				awaitingPong = false
			}

		case obs := <-e.pongCh:
			// Woken by a recorded reply; judge it by the same rule the
			// expiry path uses.
			if awaitingPong && e.pongMatches(obs, nonce, sentAt) {
				stopPongTimer()
				awaitingPong = false
			}

		case <-pongTimer.C:
			// A reply that arrived inside the window and the expiry can be
			// ready at the same moment, and a select picks between ready
			// cases at random -- so the reply could lose the draw and a
			// live link be torn down. The same happens whenever the
			// supervisor is slow to run. Judge the reply first; only a
			// window that really passed with no matching reply fails.
			if e.pongAnswered(nonce, sentAt) {
				awaitingPong = false
				continue
			}

			// On expiry the supervisor closes the connection rather than
			// only recording a fault. That unblocks the reader, every
			// request on the link is failed explicitly, and the agent
			// redials. Cancelling request contexts without closing the
			// socket would leave the reader parked on a dead peer.
			e.log.Warnf("Agent link: no pong within %s, failing the link", e.pongWait)
			e.failLink(websocket.CloseInternalServerErr, "pong timeout")
			return
		}
	}
}

// failLink ends the link with a close code. The code is a diagnostic about
// the connection and is never rendered as a request's status.
//
// It sends a Close frame where one can still be sent, then closes the
// underlying connection, which unblocks the reader so the single cleanup path
// in Serve runs.
func (e *Endpoint) failLink(code int, text string) {
	e.closeOnce.Do(func() {
		e.closeErr = fmt.Errorf("link closed with code %d: %s", code, text)

		msg := websocket.FormatCloseMessage(code, protocol.CloseText(text))
		deadline := time.Now().Add(protocol.ControlWriteTimeout)
		if err := e.ws.WriteControl(websocket.CloseMessage, msg, deadline); err != nil {
			e.log.Debugf("Agent link: could not send close frame (%d): %v", code, err)
		}
		// Closing the connection is what actually ends the link: it unblocks
		// a reader parked in ReadMessage.
		_ = e.ws.Close()
	})
}
