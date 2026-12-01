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
		writeCh:    make(chan outbound, protocol.WriterQueueCapacity),
		pongCh:     make(chan struct{}, 1),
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
		writeCh:    make(chan outbound, protocol.WriterQueueCapacity),
		pongCh:     make(chan struct{}, 1),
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
		writeCh:    make(chan outbound, protocol.WriterQueueCapacity),
		pongCh:     make(chan struct{}, 1),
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
	require.Equal(1, len(e.writeCh), "result must be queued in the write channel")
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
		writeCh:    make(chan outbound, protocol.WriterQueueCapacity),
		pongCh:     make(chan struct{}, 1),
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
		writeCh:    make(chan outbound, 1), // capacity 1
		pongCh:     make(chan struct{}, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	// Fill the queue.
	e.writeCh <- outbound{data: []byte("fill")}

	key := requestKey{origin: protocol.OriginAgent, id: "full-q"}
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
			writeCh: make(chan outbound, 8),
			pongCh:  make(chan struct{}, 1),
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
