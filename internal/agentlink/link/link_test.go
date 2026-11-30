package link

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// The endpoint under test plays the service role, and the test drives the
// other end as the agent. So a request the test sends names origin "agent",
// and the data and result it expects back name that same origin.

const testTimeout = 5 * time.Second

// peerEvent is one thing the peer observed: a decoded message, or the error
// that ended its read loop.
type peerEvent struct {
	env *protocol.Envelope
	err error
}

type harness struct {
	// peer is the raw connection the test drives. It is deliberately raw so
	// a test can send a message the encoder would refuse to build.
	peer *websocket.Conn
	// events carries what the peer read. A dedicated reader goroutine keeps
	// the peer reading at all times, because no read deadline may ever be
	// armed on a live connection: a timed-out read corrupts the connection
	// and every later read fails.
	events <-chan peerEvent
	// served receives Serve's return value once the link ends.
	served <-chan error
	// stop begins the endpoint's ordered shutdown.
	stop context.CancelFunc
	// endpointCh carries the live endpoint, published by OnConnect before
	// the reader starts. It is how a test reaches the drop counters, which
	// are the only evidence a message was dropped rather than answered.
	endpointCh chan *Endpoint
}

func newHarness(t *testing.T, handlers map[string]Handler) *harness {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	served := make(chan error, 1)
	// Buffered, because OnConnect runs on Serve's goroutine and must not
	// block it.
	endpointCh := make(chan *Endpoint, 1)
	upgrader := websocket.Upgrader{Subprotocols: []string{protocol.Subprotocol}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			served <- err
			return
		}
		served <- Serve(ctx, conn, Config{
			Role:     protocol.OriginService,
			Handlers: handlers,
			Log:      log,
			// Keep the ordered shutdown quick enough to assert on. The
			// sequence is unchanged; only how long it waits for a running
			// request to finish on its own differs.
			ShutdownBudget: 250 * time.Millisecond,
			OnConnect:      func(e *Endpoint) { endpointCh <- e },
		})
	}))
	t.Cleanup(srv.Close)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	peer, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })

	events := make(chan peerEvent, 32)
	go func() {
		defer close(events)
		for {
			_, data, err := peer.ReadMessage()
			if err != nil {
				events <- peerEvent{err: err}
				return
			}
			env, decodeErr := protocol.Decode(data)
			events <- peerEvent{env: env, err: decodeErr}
		}
	}()

	return &harness{peer: peer, events: events, served: served, stop: cancel, endpointCh: endpointCh}
}

// endpoint returns the live endpoint OnConnect published, leaving it
// available to a later call.
func (h *harness) endpoint(t *testing.T) *Endpoint {
	t.Helper()
	select {
	case e := <-h.endpointCh:
		h.endpointCh <- e
		return e
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the endpoint")
		return nil
	}
}

func (h *harness) send(t *testing.T, raw string) {
	t.Helper()
	require.NoError(t, h.peer.WriteMessage(websocket.TextMessage, []byte(raw)))
}

// recv returns the next application message the endpoint sent.
func (h *harness) recv(t *testing.T) *protocol.Envelope {
	t.Helper()
	select {
	case ev, ok := <-h.events:
		require.True(t, ok, "peer read loop ended before a message arrived")
		require.NoError(t, ev.err)
		return ev.env
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for a message")
		return nil
	}
}

// expectClose reads until the endpoint closes and returns the close code.
func (h *harness) expectClose(t *testing.T) int {
	t.Helper()
	for {
		select {
		case ev, ok := <-h.events:
			require.True(t, ok, "peer read loop ended without a close frame")
			if ev.err == nil {
				continue
			}
			var ce *websocket.CloseError
			if errors.As(ev.err, &ce) {
				return ce.Code
			}
			t.Fatalf("expected a close frame, got %v", ev.err)
		case <-time.After(testTimeout):
			t.Fatal("timed out waiting for a close frame")
		}
	}
}

// expectNoMessage asserts the endpoint sends nothing further within a short
// window -- the way a "dropped and counted" message is observed on the wire.
func (h *harness) expectNoMessage(t *testing.T) {
	t.Helper()
	select {
	case ev, ok := <-h.events:
		if !ok {
			t.Fatal("peer read loop ended unexpectedly")
		}
		if ev.err != nil {
			t.Fatalf("expected no message, but the link ended: %v", ev.err)
		}
		t.Fatalf("expected no message, but received a %s for %s", ev.env.Kind, ev.env.ID)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestUnimplementedMethodIsRefusedOnce(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"nope.not.here","params":{}}`)

	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal("r1", env.ID)
	require.Equal(protocol.ReasonMethodNotSupported, env.Status.Reason)

	// Exactly one result, and the link and its siblings are untouched.
	h.expectNoMessage(t)
}

func TestRequestForUnimplementedMethodDoesNotInspectParams(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// params carries a shape this endpoint could not validate. Because the
	// method is resolved first, the request is still refused with
	// MethodNotSupported rather than reported as a malformed request.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"future.method","params":{"unknownToUs":{"deeply":["nested"]}}}`)

	env := h.recv(t)
	require.Equal(protocol.ReasonMethodNotSupported, env.Status.Reason)
}

func TestHandlerStreamsDataThenResult(t *testing.T) {
	require := require.New(t)

	h := newHarness(t, map[string]Handler{
		"test.echo": func(ctx context.Context, req *Request, out Responder) {
			_ = out.Data(json.RawMessage(`{"content":"one"}`))
			_ = out.Data(json.RawMessage(`{"content":"two"}`))
			_ = out.Result(protocol.ReasonOK, "")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.echo","params":{}}`)

	first := h.recv(t)
	require.Equal(protocol.KindData, first.Kind)
	second := h.recv(t)
	require.Equal(protocol.KindData, second.Kind)

	// The result arrives behind the request's data, never dispatched around it.
	last := h.recv(t)
	require.Equal(protocol.KindResult, last.Kind)
	require.Equal(protocol.ReasonOK, last.Status.Reason)
}

func TestWriterDoesNotLetOneRequestStarveASibling(t *testing.T) {
	require := require.New(t)

	// The burst is several times the per-request queue, so the high-volume
	// request is certain to be waiting for room while its sibling produces.
	const burst = protocol.RequestOutputQueueCapacity * 3

	started := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.burst": func(ctx context.Context, req *Request, out Responder) {
			close(started)
			for i := 0; i < burst; i++ {
				if err := out.Data(json.RawMessage(`{"content":"busy"}`)); err != nil {
					break
				}
			}
			_ = out.Result(protocol.ReasonOK, "")
		},
		"test.single": func(ctx context.Context, req *Request, out Responder) {
			_ = out.Data(json.RawMessage(`{"content":"quiet"}`))
			_ = out.Result(protocol.ReasonOK, "")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"busy","method":"test.burst","params":{}}`)
	<-started
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"quiet","method":"test.single","params":{}}`)

	// The sibling's two messages must arrive long before the burst finishes.
	// Without a rotation they would arrive after all of it, which is the
	// starvation the discipline exists to prevent.
	var seen int
	quietDone := false
	for !quietDone {
		env := h.recv(t)
		seen++
		if env.ID == "quiet" && env.Kind == protocol.KindResult {
			quietDone = true
		}
		require.Less(seen, burst, "the sibling waited for the whole burst")
	}
}

func TestHandlerReturningWithoutResultStillFixesAnOutcome(t *testing.T) {
	require := require.New(t)

	h := newHarness(t, map[string]Handler{
		"test.silent": func(ctx context.Context, req *Request, out Responder) {},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.silent","params":{}}`)

	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal(protocol.ReasonRetrievalFailed, env.Status.Reason)
}

func TestCancelStopsOneRequestAndLeavesTheLinkOpen(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.block": func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
			_ = out.Result(protocol.ReasonCancelled, "cancelled by peer")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.block","params":{}}`)
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	h.send(t, `{"v":1,"kind":"cancel","origin":"agent","id":"r1"}`)

	env := h.recv(t)
	require.Equal(protocol.ReasonCancelled, env.Status.Reason)

	// The link is still usable: a new request is still answered.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r2","method":"absent","params":{}}`)
	next := h.recv(t)
	require.Equal("r2", next.ID)
	require.Equal(protocol.ReasonMethodNotSupported, next.Status.Reason)
}

func TestCancelForUnknownIdentifierIsDroppedIdempotently(t *testing.T) {
	h := newHarness(t, nil)

	h.send(t, `{"v":1,"kind":"cancel","origin":"agent","id":"never-existed"}`)

	// A drop is silent on the wire: never answered with a result, a cancel
	// or an error.
	h.expectNoMessage(t)
}

func TestStaleDuplicateRequestIsDroppedRatherThanAnsweredTwice(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"absent","params":{}}`)
	first := h.recv(t)
	require.Equal(protocol.ReasonMethodNotSupported, first.Status.Reason)

	// The identifier is now in the recently-completed set.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"absent","params":{}}`)
	h.expectNoMessage(t)
}

func TestDuplicateLiveIdentifierFailsTheLink(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.block": func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.block","params":{}}`)
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	// No identifier is recycled to resolve the collision: the link fails.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.block","params":{}}`)

	require.Equal(websocket.ClosePolicyViolation, h.expectClose(t))
}

func TestUnattributableMessageFailsTheLink(t *testing.T) {
	testCases := []struct {
		name      string
		raw       string
		closeCode int
	}{
		{
			name:      "When the envelope version is not 1 it should close with a protocol error",
			raw:       `{"v":2,"kind":"cancel","origin":"agent","id":"r1"}`,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When a routing member is missing it should close with a protocol error",
			raw:       `{"v":1,"kind":"cancel","origin":"agent"}`,
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the message is not a JSON object it should close with a protocol error",
			raw:       `"just a string"`,
			closeCode: websocket.CloseProtocolError,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.send(t, tc.raw)
			require.New(t).Equal(tc.closeCode, h.expectClose(t))
		})
	}
}

func TestBinaryMessageFailsTheLink(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	require.NoError(h.peer.WriteMessage(websocket.BinaryMessage, []byte("binary is not used")))

	require.Equal(websocket.CloseProtocolError, h.expectClose(t))
}

func TestOversizeMessageFailsTheLinkWithMessageTooBig(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// The read limit is link-scoped: the library sends 1009 and the
	// connection ends, rather than one request failing.
	oversize := strings.Repeat("x", int(protocol.MaxMessageBytes)+1024)
	require.NoError(h.peer.WriteMessage(websocket.TextMessage, []byte(oversize)))

	require.Equal(websocket.CloseMessageTooBig, h.expectClose(t))
}

func TestMessageFromTheWrongSenderRoleIsDropped(t *testing.T) {
	h := newHarness(t, nil)

	// The peer is the agent. A data message naming origin "agent" would have
	// to come from the service, so arriving from the agent it is a role
	// violation: dropped and counted, nothing answered.
	h.send(t, `{"v":1,"kind":"data","origin":"agent","id":"r1","payload":{}}`)

	h.expectNoMessage(t)
}

func TestResultNamingAnUnknownPairIsDropped(t *testing.T) {
	h := newHarness(t, nil)

	// A result naming a service-originated request this endpoint never
	// originated: dropped and counted, never answered, so no error can
	// bounce between peers.
	h.send(t, `{"v":1,"kind":"result","origin":"service","id":"never","status":{"reason":"OK"}}`)

	h.expectNoMessage(t)
}

func TestMalformedRequestIsAnsweredAndLeavesTheLinkOpen(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// An unknown member is attributable, so it fails only this request --
	// and because the offending message is a request, its originator is
	// answered rather than left waiting.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"absent","params":{},"surprise":1}`)

	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal("r1", env.ID)
	require.Equal(protocol.ReasonRetrievalFailed, env.Status.Reason)

	// Exactly one answer, and the link still works.
	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r2","method":"absent","params":{}}`)
	next := h.recv(t)
	require.Equal("r2", next.ID)
	require.Equal(protocol.ReasonMethodNotSupported, next.Status.Reason)
}

func TestMalformedResponderMessageIsNotAnswered(t *testing.T) {
	h := newHarness(t, nil)

	// A malformed result names a request this endpoint never originated.
	// A result is never replied to, which is what makes an error loop
	// between two peers structurally impossible.
	h.send(t, `{"v":1,"kind":"result","origin":"service","id":"r1","status":{"reason":"OK"},"surprise":1}`)

	h.expectNoMessage(t)
}

func TestShutdownFailsRunningRequestsBeforeClosing(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.follow": func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
			_ = out.Result(protocol.ReasonRetrievalFailed, "endpoint is shutting down")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.follow","params":{}}`)
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	h.stop()

	// The per-request result arrives before the Close frame: the link is the
	// only way to deliver it, so closing first would lose it.
	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal("r1", env.ID)
	require.Equal(protocol.ReasonRetrievalFailed, env.Status.Reason)

	require.Equal(websocket.CloseGoingAway, h.expectClose(t))
}

func TestServeReturnsWhenThePeerClosesCleanly(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done")
	require.NoError(h.peer.WriteControl(websocket.CloseMessage, msg, time.Now().Add(testTimeout)))

	select {
	case err := <-h.served:
		// A clean 1000 ends the link; it is never a request's success.
		require.Error(err)
	case <-time.After(testTimeout):
		t.Fatal("Serve did not return after a clean close")
	}
}

func TestRingSetEvictsOldestFirst(t *testing.T) {
	require := require.New(t)

	s := newRingSet(2)
	a := requestKey{origin: protocol.OriginAgent, id: "a"}
	b := requestKey{origin: protocol.OriginAgent, id: "b"}
	c := requestKey{origin: protocol.OriginAgent, id: "c"}

	s.add(a)
	s.add(b)
	require.True(s.has(a))
	require.True(s.has(b))

	s.add(c)
	require.Equal(2, s.len())
	require.False(s.has(a), "the oldest identifier should have been evicted")
	require.True(s.has(b))
	require.True(s.has(c))
}

func TestRingSetIgnoresRepeatedAdds(t *testing.T) {
	require := require.New(t)

	s := newRingSet(4)
	k := requestKey{origin: protocol.OriginService, id: "x"}
	s.add(k)
	s.add(k)

	require.Equal(1, s.len())
}

func TestWorkerDataAfterDrainingIsRejected(t *testing.T) {
	// After the draining flag is set, worker Data must fail cleanly
	// rather than landing after the writer barrier.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	e := &Endpoint{
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey{origin: protocol.OriginAgent, id: "drain-data"}
	st := &requestState{}
	r := &responder{endpoint: e, key: key, state: st}

	// Data before draining succeeds.
	require.NoError(r.Data(json.RawMessage(`{"ok":true}`)))

	// Set draining.
	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	// Data after draining fails cleanly.
	err := r.Data(json.RawMessage(`{"late":true}`))
	require.Error(err, "Data after draining must be rejected")
}

func TestWorkerResultAfterDrainingIsRejectedWithoutClose(t *testing.T) {
	// After the cutoff, a worker's Result must be rejected without
	// committing the one-shot and without calling failLink — the
	// scheduled drain already sends the Close frame.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	e := &Endpoint{
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey{origin: protocol.OriginAgent, id: "drain-result"}
	st := &requestState{}

	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	resErr := e.sendResultOnce(key, st, protocol.ReasonOK, "")
	require.Error(resErr, "sendResultOnce after draining must fail")
	require.False(st.resultSent.Load(), "resultSent must NOT be committed after cutoff")
	require.Nil(e.closeErr, "link must NOT be failed — the scheduled drain sends Close")
}

func TestPreCutoffResultIsQueued(t *testing.T) {
	// A result committed before the cutoff must be in the writer queue
	// ahead of any barrier, not rejected.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	e := &Endpoint{
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey{origin: protocol.OriginAgent, id: "pre-cutoff"}
	st := &requestState{}

	// Not draining — pre-cutoff result should succeed.
	resErr := e.sendResultOnce(key, st, protocol.ReasonOK, "")
	require.NoError(resErr)
	require.True(st.resultSent.Load())

	// A message is in the write channel.
	require.Equal(1, len(e.out.queues[key].items), "result must be queued in the request's output queue")
}

func TestDataCannotFollowCommittedResult(t *testing.T) {
	// Data must not be enqueued after a Result has been committed for
	// the same request, even if both happen before the cutoff.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	e := &Endpoint{
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey{origin: protocol.OriginAgent, id: "data-after-result"}
	st := &requestState{}
	r := &responder{endpoint: e, key: key, state: st}

	// Commit a result first.
	require.NoError(e.sendResultOnce(key, st, protocol.ReasonOK, ""))

	// Data after committed result must be rejected.
	err := r.Data(json.RawMessage(`{"late":true}`))
	require.Error(err, "Data after committed result must fail")
}

func TestTerminalResultOnFullQueueFailsLink(t *testing.T) {
	// When the writer queue is full, a committed terminal result must
	// fail the link rather than being silently lost.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	// The peer reports the error that ended its read loop, so the test can
	// assert the connection really closed rather than only that the
	// endpoint recorded a close internally.
	peerEnded := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, upErr := upgrader.Upgrade(w, r, nil)
		if upErr != nil {
			peerEnded <- upErr
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				peerEnded <- err
				return
			}
		}
	}))
	defer srv.Close()

	dialer := &websocket.Dialer{}
	ws, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer ws.Close()

	e := &Endpoint{
		ws:         ws,
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	// Fill the request's output queue.
	key := requestKey{origin: protocol.OriginAgent, id: "full-q"}
	for i := 0; i < protocol.RequestOutputQueueCapacity; i++ {
		require.NoError(e.out.offer(key, []byte("fill"), protocol.RequestOutputQueueCapacity, false))
	}
	st := &requestState{}

	resErr := e.sendResultOnce(key, st, protocol.ReasonOK, "")
	require.Error(resErr)
	require.True(st.resultSent.Load(), "resultSent must be committed irrevocably")
	require.NotNil(e.closeErr, "link must be failed on full queue")

	// The peer must observe the closure: a committed terminal result that
	// cannot be delivered has to end the connection on the wire, not just
	// in this endpoint's bookkeeping.
	select {
	case err := <-peerEnded:
		var ce *websocket.CloseError
		require.ErrorAs(err, &ce, "peer must observe a close frame, got %v", err)
		require.Equal(websocket.CloseInternalServerErr, ce.Code)
	case <-time.After(testTimeout):
		t.Fatal("peer never observed the link closing")
	}
}

func TestLateHandlerReturnAfterShutdownDoesNotSendEarlyClose(t *testing.T) {
	// After shutdown begins, the handler's context is cancelled and the
	// handler returns its result. The result must arrive before the Close
	// frame, and the handler's late return must not trigger a second Close
	// that could overtake queued valid results. This exercises the full
	// Serve+shutdown path through the real harness.
	require := require.New(t)

	handlerStarted := make(chan struct{})
	handlerReturned := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.late": func(ctx context.Context, req *Request, out Responder) {
			close(handlerStarted)
			<-ctx.Done()
			// Handler sends its result after cancellation, then returns.
			_ = out.Result(protocol.ReasonRetrievalFailed, "shutting down")
			close(handlerReturned)
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.late","params":{}}`)

	// Synchronise on the handler actually running rather than on a sleep:
	// shutdown must begin with the request genuinely in flight, and a
	// fixed pause only makes that likely.
	select {
	case <-handlerStarted:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	h.stop() // begin ordered shutdown

	// The handler's result must arrive before the Close frame.
	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal("r1", env.ID)

	// Exactly one Close frame follows, with GoingAway.
	code := h.expectClose(t)
	require.Equal(websocket.CloseGoingAway, code, "must be a single graceful GoingAway, not an early error close")

	// Handler must have completed.
	select {
	case <-handlerReturned:
	case <-time.After(testTimeout):
		t.Fatal("handler did not return")
	}
}

func TestMalformedResponderMessageFromTheWrongSenderRoleCannotCancelActiveWork(t *testing.T) {
	// Sender roles are enforced on the error path as well as the happy
	// path. A data message naming the agent's own origin would have to come
	// from the service, so arriving from the agent it is a role violation.
	// Being malformed makes it attributable, which is precisely the path
	// that would otherwise reach the named request and cancel work the
	// sender has no standing to touch.
	require := require.New(t)

	handlerStarted := make(chan struct{})
	handlerCancelled := make(chan struct{})
	h := newHarness(t, map[string]Handler{
		"test.long": func(ctx context.Context, req *Request, out Responder) {
			close(handlerStarted)
			<-ctx.Done()
			close(handlerCancelled)
			_ = out.Result(protocol.ReasonRetrievalFailed, "cancelled")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.long","params":{}}`)
	select {
	case <-handlerStarted:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	// A data message for an agent-originated request, missing its required
	// payload member: it decodes to a request-scoped violation naming
	// agent/r1, the key of the request now running.
	h.send(t, `{"v":1,"kind":"data","origin":"agent","id":"r1"}`)

	// Nothing is answered -- a malformed responder message is never replied
	// to -- and the link stays open.
	h.expectNoMessage(t)

	select {
	case <-handlerCancelled:
		t.Fatal("a wrong-role violation cancelled the active request")
	default:
	}

	counters := h.endpoint(t).Counters()
	require.Equal(uint64(1), counters.RequestViolations.Load(), "the message must be seen as a request violation")
	require.Equal(uint64(1), counters.DroppedRoleViolation.Load(), "the violation must be dropped for its sender role")
}

func TestOriginatedOutcomeIsRecordedOnceUnderConcurrentCompletion(t *testing.T) {
	// A local cancel and the peer's terminal result can land together. The
	// outcome is fixed exactly once: one result event, then the channel is
	// closed. No second event, no send on a closed channel, and the request
	// is retired from the endpoint exactly once.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	// Repeated so the two orderings are both exercised; -race makes an
	// unsynchronised transition fail rather than flake quietly.
	for i := 0; i < 50; i++ {
		e := &Endpoint{
			log:        log,
			role:       protocol.OriginService,
			active:     map[requestKey]*requestState{},
			originated: map[requestKey]*Originated{},
			completed:  newRingSet(16),
			// Room for the request and the cancel; nothing drains it.
			out:    newSendQueues(),
			pongCh: make(chan pongObservation, 1),
		}
		e.linkCtx, e.linkCancel = context.WithCancel(context.Background())

		o, err := e.Originate("req-1", "test.method", nil, nil)
		require.NoError(err)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = o.Cancel(protocol.ReasonCancelled, "local cancel")
		}()
		go func() {
			defer wg.Done()
			o.offer(&protocol.Envelope{
				Kind:   protocol.KindResult,
				Origin: protocol.OriginService,
				ID:     "req-1",
				Status: &protocol.Status{Reason: protocol.ReasonOK},
			})
		}()
		wg.Wait()

		// Draining to completion also proves the channel was closed exactly
		// once: a second close would have panicked already.
		results := 0
		for ev := range o.Events() {
			require.Equal(protocol.KindResult, ev.Kind, "only the terminal event may be delivered here")
			results++
		}
		require.Equal(1, results, "the outcome must be recorded exactly once")

		e.mu.Lock()
		_, stillOutstanding := e.originated[o.key]
		retired := e.completed.has(o.key)
		e.mu.Unlock()
		require.False(stillOutstanding, "the request must be retired from the endpoint")
		require.True(retired, "the identifier must be recorded as completed")

		e.linkCancel()
	}
}

// newQueueOnlyEndpoint returns an endpoint with no connection behind it. The
// writer queue is the observation point: nothing drains it, so a test can
// assert exactly what admission let through.
func newQueueOnlyEndpoint(t *testing.T) *Endpoint {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	e := &Endpoint{
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	e.linkCtx, e.linkCancel = context.WithCancel(context.Background())
	t.Cleanup(e.linkCancel)
	return e
}

// dequeueEnvelope takes the next queued message and decodes it.
func dequeueEnvelope(t *testing.T, e *Endpoint) *protocol.Envelope {
	t.Helper()
	msg, ok := e.out.take()
	if !ok {
		t.Fatal("expected a queued message, the queue is empty")
		return nil
	}
	e.out.written()
	env, err := protocol.Decode(msg.data)
	require.NoError(t, err)
	return env
}

// requireNothingQueued asserts admission let nothing through.
func requireNothingQueued(t *testing.T, e *Endpoint) {
	t.Helper()
	if msg, ok := e.out.take(); ok {
		t.Fatalf("expected nothing queued, got %s", msg.data)
	}
}

func TestRefusalIsRetiredExactlyWhenItIsQueued(t *testing.T) {
	// Deciding a refusal, retiring its identifier and admitting it to the
	// writer queue are one step, so the two sides of the shutdown cutoff
	// cannot disagree. Retiring an identifier whose refusal was never
	// queued would consume it -- a later request naming it is dropped as a
	// stale duplicate -- while the peer waits for a result that is never
	// sent.
	testCases := []struct {
		name     string
		draining bool
		queued   bool
	}{
		{
			name:     "When the cutoff has not been taken it should queue the refusal and retire its identifier",
			draining: false,
			queued:   true,
		},
		{
			name:     "When the cutoff has been taken it should queue nothing and leave the identifier unconsumed",
			draining: true,
			queued:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			e := newQueueOnlyEndpoint(t)

			e.mu.Lock()
			e.refusing = true
			e.draining = tc.draining
			e.mu.Unlock()

			key := requestKey{origin: protocol.OriginAgent, id: "refused-1"}
			// Exactly as the reader does it: decide and admit under the
			// lock, then report the outcome once it is released.
			e.mu.Lock()
			admitErr := e.admitResultLocked(key, protocol.ReasonRetrievalFailed, "endpoint is shutting down")
			e.mu.Unlock()
			e.reportResultAdmission(key, admitErr)

			if tc.queued {
				env := dequeueEnvelope(t, e)
				require.Equal(protocol.KindResult, env.Kind)
				require.Equal(key.id, env.ID)
				require.Equal(protocol.ReasonRetrievalFailed, env.Status.Reason)
			} else {
				requireNothingQueued(t, e)
			}

			e.mu.Lock()
			retired := e.completed.has(key)
			e.mu.Unlock()
			require.Equal(tc.queued, retired,
				"an identifier must be retired exactly when its refusal reached the writer")
		})
	}
}

func TestRequestArrivingDuringShutdownIsRefusedThroughTheSameAdmission(t *testing.T) {
	// The reader takes no cutoff decision of its own before handing the
	// refusal to admission, so the decision cannot be taken on one side of
	// the cutoff while the enqueue lands on the other.
	require := require.New(t)
	e := newQueueOnlyEndpoint(t)

	e.mu.Lock()
	e.refusing = true
	e.mu.Unlock()

	key := requestKey{origin: protocol.OriginAgent, id: "late-1"}
	lv := e.dispatchRequest(&protocol.Envelope{
		Kind:   protocol.KindRequest,
		Origin: key.origin,
		ID:     key.id,
		Method: "test.method",
	})
	require.Nil(lv, "a refusal must never fail the link")

	env := dequeueEnvelope(t, e)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal(key.id, env.ID)
	require.Equal(protocol.ReasonRetrievalFailed, env.Status.Reason)

	e.mu.Lock()
	retired := e.completed.has(key)
	e.mu.Unlock()
	require.True(retired, "a refusal that was sent must retire its identifier")
}

func TestHandlerResultIsTheOnlyOutcomeThePeerObserves(t *testing.T) {
	// The handler fixes the outcome and then returns. finishRequest must
	// not follow it with a second, contradicting result. Asserted on the
	// wire, because the peer's view is the contract -- the committed flag
	// is only how the endpoint remembers it.
	require := require.New(t)

	resultErr := make(chan error, 1)
	h := newHarness(t, map[string]Handler{
		"test.one": func(ctx context.Context, req *Request, out Responder) {
			resultErr <- out.Result(protocol.ReasonOK, "done")
		},
	})

	h.send(t, `{"v":1,"kind":"request","origin":"agent","id":"r1","method":"test.one","params":{}}`)

	env := h.recv(t)
	require.Equal(protocol.KindResult, env.Kind)
	require.Equal("r1", env.ID)
	require.Equal(protocol.ReasonOK, env.Status.Reason)

	select {
	case err := <-resultErr:
		require.NoError(err)
	case <-time.After(testTimeout):
		t.Fatal("handler did not return")
	}

	// The handler has returned, so finishRequest has run: no fallback.
	h.expectNoMessage(t)
}

func TestOriginateIsEitherFullyAdmittedOrRefusedAtTeardown(t *testing.T) {
	// Admission and teardown hand off cleanly. A request admitted before
	// teardown is failed by it, so its consumer always sees a terminal
	// event; once teardown has begun admission is refused outright rather
	// than returning a handle nothing will ever complete.
	require := require.New(t)
	e := newQueueOnlyEndpoint(t)

	admitted, err := e.Originate("before-teardown", "test.method", nil, nil)
	require.NoError(err)

	e.failAllActive()

	ev, ok := <-admitted.Events()
	require.True(ok, "an admitted request must be failed explicitly, never left open")
	require.Equal(protocol.KindResult, ev.Kind)
	require.Equal(protocol.ReasonRetrievalFailed, ev.Status.Reason)
	_, more := <-admitted.Events()
	require.False(more, "the channel closes after the terminal event")

	_, err = e.Originate("after-teardown", "test.method", nil, nil)
	require.Error(err, "admission must be refused once teardown has begun")

	e.mu.Lock()
	_, leaked := e.originated[requestKey{origin: protocol.OriginService, id: "after-teardown"}]
	e.mu.Unlock()
	require.False(leaked, "a refused request must leave no registration behind")
}

func TestOutboundCancelRespectsTheWriterCutoff(t *testing.T) {
	// A cancel is an outbound message like any other: queued after the
	// writer barrier it would sit behind the Close frame and never be
	// sent. The local outcome is fixed before the cancel is attempted, so
	// refusing the enqueue must not leave the request unfinished.
	require := require.New(t)
	e := newQueueOnlyEndpoint(t)

	o, err := e.Originate("cancel-after-cutoff", "test.method", nil, nil)
	require.NoError(err)
	// Drop the request message so only the cancel can be observed.
	require.NotNil(dequeueEnvelope(t, e))

	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	cancelErr := o.Cancel(protocol.ReasonCancelled, "giving up")
	require.ErrorIs(cancelErr, errLinkClosed, "the cancel must be refused after the cutoff")
	requireNothingQueued(t, e)

	// Local completion is preserved regardless: one terminal event, then
	// the channel closes.
	ev, ok := <-o.Events()
	require.True(ok, "the request must still complete locally")
	require.Equal(protocol.KindResult, ev.Kind)
	require.Equal(protocol.ReasonCancelled, ev.Status.Reason)
	_, more := <-o.Events()
	require.False(more)
}

func TestRepeatedIdentifierIsStaleOnlyOnceItsResultIsSent(t *testing.T) {
	// A repeat of an identifier whose worker is still pending is a genuine
	// collision and fails the link. Once that worker's terminal result has
	// been admitted the identifier is spoken for and nothing is ambiguous,
	// so the repeat is the ordinary stale duplicate -- and the worker stays
	// tracked until its own cleanup retires it.
	testCases := []struct {
		name          string
		resultSent    bool
		wantViolation bool
	}{
		{
			name:          "When the first request is still pending it should fail the link",
			resultSent:    false,
			wantViolation: true,
		},
		{
			name:          "When the first request's result is already sent it should drop the repeat as stale",
			resultSent:    true,
			wantViolation: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			e := newQueueOnlyEndpoint(t)

			key := requestKey{origin: protocol.OriginAgent, id: "repeat-1"}
			st := &requestState{cancel: func() {}, done: make(chan struct{})}
			st.resultSent.Store(tc.resultSent)
			e.mu.Lock()
			e.active[key] = st
			e.mu.Unlock()

			lv := e.dispatchRequest(&protocol.Envelope{
				Kind:   protocol.KindRequest,
				Origin: key.origin,
				ID:     key.id,
				Method: "test.method",
			})

			if tc.wantViolation {
				require.NotNil(lv, "a pending collision must fail the link")
				require.Equal(websocket.ClosePolicyViolation, lv.CloseCode)
			} else {
				require.Nil(lv, "a settled identifier must not fail the link")
				require.Equal(uint64(1), e.counters.DroppedStaleDuplicate.Load())
				requireNothingQueued(t, e)
			}

			// Either way the worker stays tracked for its own cleanup.
			e.mu.Lock()
			_, stillTracked := e.active[key]
			e.mu.Unlock()
			require.True(stillTracked, "the worker must remain tracked until it retires itself")
		})
	}
}

// newSupervisedEndpoint runs the real supervisor over a real connection at
// test timings. peerPong, when set, replaces the peer's default Ping
// handling so a test can answer with something other than a correct echo.
// It returns the endpoint and a channel closed when the supervisor
// returns. The supervisor returns only when it fails the link or when the
// link context is cancelled, so that channel is a race-free way to observe
// whether the keepalive tore the link down.
func newSupervisedEndpoint(t *testing.T, pingInterval, pongWait time.Duration, peerPong func(*websocket.Conn, string) error) (*Endpoint, <-chan struct{}) {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if peerPong != nil {
			conn.SetPingHandler(func(appData string) error { return peerPong(conn, appData) })
		}
		// The peer must keep reading for its Ping handling to run at all.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	ws, _, err := (&websocket.Dialer{}).Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	e := &Endpoint{
		ws:           ws,
		log:          log,
		role:         protocol.OriginService,
		active:       map[requestKey]*requestState{},
		originated:   map[requestKey]*Originated{},
		completed:    newRingSet(16),
		out:          newSendQueues(),
		pongCh:       make(chan pongObservation, 1),
		pingInterval: pingInterval,
		pongWait:     pongWait,
	}
	e.linkCtx, e.linkCancel = context.WithCancel(context.Background())
	t.Cleanup(e.linkCancel)

	// Installed exactly as Serve installs it.
	ws.SetPongHandler(func(appData string) error {
		e.recordPong(pongObservation{nonce: decodePingNonce(appData), at: time.Now()})
		return nil
	})

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	// Closing the connection is what unblocks the read loop, so it has to
	// happen before this waits for it.
	t.Cleanup(func() { _ = ws.Close(); <-readerDone })

	supervisorDone := make(chan struct{})
	go func() {
		defer close(supervisorDone)
		e.runSupervisor()
	}()
	t.Cleanup(func() { e.linkCancel(); <-supervisorDone })

	return e, supervisorDone
}

func TestKeepaliveKeepsALinkWhosePeerEchoesCorrectly(t *testing.T) {
	// The whole decision path, over a real connection: Pings go out with a
	// nonce, the peer echoes it per RFC 6455, and every reply is matched
	// and accepted -- including one recorded while WriteControl was still
	// returning, which is the window that previously lost a fast reply.
	// Many cycles pass and the link is never failed.
	_, supervisorDone := newSupervisedEndpoint(t, 10*time.Millisecond, 50*time.Millisecond, nil)

	// Far more than one ping/pong cycle, and well past a pongWait.
	select {
	case <-supervisorDone:
		t.Fatal("a correctly answered keepalive must never fail the link")
	case <-time.After(400 * time.Millisecond):
	}
}

func TestKeepaliveFailsWhenRepliesNeverMatchThePing(t *testing.T) {
	// A peer that answers every Ping with a Pong carrying something other
	// than the echo cannot satisfy the wait: an unmatched reply is not
	// evidence that this Ping was answered. The link fails on the deadline
	// exactly as it would with no reply at all.
	_, supervisorDone := newSupervisedEndpoint(t, 10*time.Millisecond, 50*time.Millisecond,
		func(conn *websocket.Conn, _ string) error {
			return conn.WriteControl(websocket.PongMessage, []byte("not-the-echo"),
				time.Now().Add(time.Second))
		})

	select {
	case <-supervisorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("unmatched replies must not keep a link alive")
	}
}

func TestPongMatchingAcceptsOnlyATimelyEchoOfTheLivePing(t *testing.T) {
	// The single rule both keepalive paths apply. pongAnswered is what the
	// expiry branch calls, so a matching reply recorded before the timer
	// fired wins even though the timer is already ready and the supervisor
	// only looked afterwards.
	const live = uint64(7)
	pongWait := 50 * time.Millisecond
	sentAt := time.Now()

	testCases := []struct {
		name   string
		obs    pongObservation
		accept bool
	}{
		{
			name:   "When the echo matches the live ping inside the window it should answer the wait",
			obs:    pongObservation{nonce: live, at: sentAt.Add(10 * time.Millisecond)},
			accept: true,
		},
		{
			name:   "When the reply arrived while the ping was still being written it should answer the wait",
			obs:    pongObservation{nonce: live, at: sentAt},
			accept: true,
		},
		{
			name:   "When the echo is of an earlier ping it should not answer the wait",
			obs:    pongObservation{nonce: live - 1, at: sentAt.Add(10 * time.Millisecond)},
			accept: false,
		},
		{
			name:   "When the reply carries no echo of ours it should not answer the wait",
			obs:    pongObservation{nonce: 0, at: sentAt.Add(10 * time.Millisecond)},
			accept: false,
		},
		{
			name:   "When a matching echo arrives after the deadline it should not answer the wait",
			obs:    pongObservation{nonce: live, at: sentAt.Add(pongWait + time.Millisecond)},
			accept: false,
		},
		{
			name:   "When the reply predates the ping it should not answer the wait",
			obs:    pongObservation{nonce: live, at: sentAt.Add(-time.Millisecond)},
			accept: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			e := newQueueOnlyEndpoint(t)
			e.pongWait = pongWait

			e.recordPong(tc.obs)
			require.Equal(tc.accept, e.pongAnswered(live, sentAt))
			require.False(e.pongAnswered(live, sentAt), "the observation must be consumed either way")
		})
	}
}

func TestRecordPongKeepsTheNewestObservation(t *testing.T) {
	// Depth one, latest wins: a stale reply already sitting in the queue
	// must not keep the matching one out behind it.
	require := require.New(t)
	e := newQueueOnlyEndpoint(t)

	sentAt := time.Now()
	e.recordPong(pongObservation{nonce: 1, at: sentAt})
	e.recordPong(pongObservation{nonce: 2, at: sentAt})

	require.True(e.pongAnswered(2, sentAt), "the newer observation must be the one kept")
}

// recordingEndpoint is an endpoint whose writer is replaced by a recorder.
// It has a real connection behind it, because failing the link writes a
// control frame, and it records the order in which messages and the
// shutdown barrier actually reach the writer.
type recordingEndpoint struct {
	*Endpoint

	mu    sync.Mutex
	order []string
	stop  chan struct{}
	done  chan struct{}
}

func newRecordingEndpoint(t *testing.T) *recordingEndpoint {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	ws, _, err := (&websocket.Dialer{}).Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })

	e := &Endpoint{
		ws:         ws,
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	e.linkCtx, e.linkCancel = context.WithCancel(context.Background())
	t.Cleanup(e.linkCancel)

	r := &recordingEndpoint{
		Endpoint: e,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go func() {
		defer close(r.done)
		for {
			msg, ok := e.out.take()
			if !ok {
				select {
				case <-r.stop:
					return
				case <-e.out.wake:
				}
				continue
			}
			r.mu.Lock()
			env, decErr := protocol.Decode(msg.data)
			if decErr != nil {
				r.order = append(r.order, "undecodable")
			} else {
				r.order = append(r.order, string(env.Kind)+":"+env.ID)
			}
			r.mu.Unlock()
			e.out.written()
		}
	}()
	t.Cleanup(func() { close(r.stop); <-r.done })
	return r
}

func (r *recordingEndpoint) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

func TestRefusalNeverLandsAfterTheWriterBarrier(t *testing.T) {
	// The real ordering property, raced against the real barrier: a
	// refusal and the shutdown cutoff contend for the endpoint mutex, and
	// whichever wins, the refusal is either queued strictly ahead of the
	// barrier or never queued at all. A refusal that reached the writer
	// after the barrier would be lost behind the Close frame, and an
	// identifier retired without a refusal would make the peer wait for a
	// result that never comes.
	require := require.New(t)

	admitted, dropped := 0, 0
	for i := 0; i < 40; i++ {
		r := newRecordingEndpoint(t)
		key := requestKey{origin: protocol.OriginAgent, id: "refused-race"}

		r.markRefusing()

		var (
			wg sync.WaitGroup
			lv *protocol.LinkViolation
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.Endpoint.finishShutdown(nil)
		}()
		go func() {
			defer wg.Done()
			lv = r.Endpoint.dispatchRequest(&protocol.Envelope{
				Kind:   protocol.KindRequest,
				Origin: key.origin,
				ID:     key.id,
				Method: "test.method",
			})
		}()
		wg.Wait()

		require.Nil(lv, "a refusal must never fail the link, on either side of the cutoff")

		r.Endpoint.mu.Lock()
		retired := r.Endpoint.completed.has(key)
		r.Endpoint.mu.Unlock()

		// Close is only sent once the queues have drained, so an admitted
		// refusal has reached the writer by the time shutdown returns; the
		// recorder only needs a moment to note it.
		if retired {
			admitted++
			require.Eventually(func() bool {
				return indexOf(r.recorded(), "result:"+key.id) >= 0
			}, 2*time.Second, time.Millisecond, "an admitted refusal must reach the writer: %v", r.recorded())
		} else {
			dropped++
			require.Equal(-1, indexOf(r.recorded(), "result:"+key.id), "a dropped refusal must never be queued")
		}
	}

	// Which side each iteration landed on is scheduler-dependent; the
	// invariant asserted above is what must hold either way. The
	// deterministic coverage of both sides is
	// TestRefusalIsRetiredExactlyWhenItIsQueued.
	t.Logf("refusals admitted before the cutoff: %d, dropped after the cutoff: %d", admitted, dropped)
}

// markRefusing applies shutdown step 1, which is what makes
// dispatchRequest choose a refusal at all.
func (r *recordingEndpoint) markRefusing() {
	r.Endpoint.mu.Lock()
	r.Endpoint.refusing = true
	r.Endpoint.mu.Unlock()
}

func indexOf(items []string, want string) int {
	for i, item := range items {
		if item == want {
			return i
		}
	}
	return -1
}

func TestAdmittedRequestIsQueuedAheadOfTheBarrierAndStillEndsExplicitly(t *testing.T) {
	// The ordering half of the admission/teardown handoff, observed at the
	// real writer: a request admitted before the cutoff has already reached
	// the writer ahead of the shutdown barrier, so it cannot be stranded
	// behind the Close frame -- and teardown still fails it explicitly, so
	// its consumer sees a terminal event rather than a silent close.
	require := require.New(t)

	r := newRecordingEndpoint(t)
	o, err := r.Endpoint.Originate("before-barrier", "test.method", nil, nil)
	require.NoError(err)

	r.markRefusing()
	r.Endpoint.finishShutdown([]*Originated{o})

	// The Close frame waits for the queues to drain, so an admitted request
	// is already queued ahead of it; the recorder only needs a moment to
	// note it.
	require.Eventually(func() bool {
		return indexOf(r.recorded(), "request:before-barrier") >= 0
	}, 2*time.Second, time.Millisecond, "the admitted request must reach the writer: %v", r.recorded())

	ev, ok := <-o.Events()
	require.True(ok, "teardown must fail an admitted request explicitly")
	require.Equal(protocol.KindResult, ev.Kind)
	require.Equal(protocol.ReasonRetrievalFailed, ev.Status.Reason)
	_, more := <-o.Events()
	require.False(more, "the channel closes after the terminal event")

	// Past the cutoff nothing new is admitted, so nothing can appear
	// after the barrier.
	_, err = r.Endpoint.Originate("after-barrier", "test.method", nil, nil)
	require.Error(err, "admission must be refused once teardown has begun")
	require.Equal(-1, indexOf(r.recorded(), "request:after-barrier"),
		"nothing may reach the writer after the barrier")
}

func TestConcurrentResultAndCleanupOnAFullQueueYieldOneOutcomeAndACloseThePeerSees(t *testing.T) {
	// The responder's Result and the worker's cleanup can run together.
	// With the writer queue full the committed result cannot be delivered,
	// so the contract falls back to the link: the outcome is committed
	// exactly once, no second result is produced, and the peer observes
	// the connection closing rather than waiting on an open link.
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	peerEnded := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, upErr := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if upErr != nil {
			peerEnded <- upErr
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				peerEnded <- err
				return
			}
		}
	}))
	defer srv.Close()

	ws, _, err := (&websocket.Dialer{}).Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = ws.Close() }()

	e := &Endpoint{
		ws:         ws,
		log:        log,
		role:       protocol.OriginService,
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	e.linkCtx, e.linkCancel = context.WithCancel(context.Background())
	defer e.linkCancel()

	key := requestKey{origin: protocol.OriginAgent, id: "full-race"}

	// Nothing drains the queue, and it is already full.
	for i := 0; i < protocol.RequestOutputQueueCapacity; i++ {
		require.NoError(e.out.offer(key, []byte("filler"), protocol.RequestOutputQueueCapacity, false))
	}
	st := &requestState{cancel: func() {}, done: make(chan struct{})}
	e.mu.Lock()
	e.active[key] = st
	e.mu.Unlock()

	r := &responder{endpoint: e, key: key, state: st}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = r.Result(protocol.ReasonOK, "done")
	}()
	go func() {
		defer wg.Done()
		e.finishRequest(key, st)
	}()
	wg.Wait()

	require.True(st.resultSent.Load(), "the outcome must be committed exactly once")

	// The filler is still there and nothing else got in behind it.
	require.Len(e.out.queues[key].items, protocol.RequestOutputQueueCapacity, "no result may be queued when the queue was full")

	e.mu.Lock()
	_, stillActive := e.active[key]
	retired := e.completed.has(key)
	e.mu.Unlock()
	require.False(stillActive, "cleanup must retire the worker")
	require.True(retired)

	select {
	case perr := <-peerEnded:
		var ce *websocket.CloseError
		require.ErrorAs(perr, &ce, "the peer must observe a close frame, got %v", perr)
		require.Equal(websocket.CloseInternalServerErr, ce.Code)
	case <-time.After(testTimeout):
		t.Fatal("the peer never observed the link closing")
	}
}
