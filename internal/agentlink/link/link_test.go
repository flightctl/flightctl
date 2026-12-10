package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// The endpoint under test plays the service role and the test drives the
// other end. The envelope carries no originator, so a message's direction is
// established by which side holds the identifier: a request the test sends
// becomes one the endpoint serves, and the responses it expects back carry
// that same identifier.

const testTimeout = 5 * time.Second

// peerEvent is one thing the peer observed: a decoded message, or the error
// that ended its read loop.
type peerEvent struct {
	env *protocol.Envelope
	// msgType is the WebSocket frame type the message arrived in. It is
	// recorded so a test can assert the transport claim on the frame itself
	// rather than on what the decoder made of its bytes.
	msgType int
	err     error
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

func newHarness(t *testing.T, handlers map[protocol.Arm]Handler) *harness {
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
			Role:     protocol.RoleService,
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
			msgType, data, err := peer.ReadMessage()
			if err != nil {
				events <- peerEvent{err: err}
				return
			}
			env, decodeErr := protocol.Decode(data)
			events <- peerEvent{env: env, msgType: msgType, err: decodeErr}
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

func (h *harness) send(t *testing.T, msg []byte) {
	t.Helper()
	require.NoError(t, h.peer.WriteMessage(websocket.BinaryMessage, msg))
}

// logRequest is the one request arm this build implements. Tests that only
// need "some well-formed request" use it.
func logRequest() *wirepb.Request {
	return &wirepb.Request{Kind: &wirepb.Request_Log{Log: &wirepb.LogRequest{
		Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}},
	}}}
}

func logChunk(content string) *wirepb.Response {
	return &wirepb.Response{Kind: &wirepb.Response_Log{
		Log: &wirepb.LogResponse{Content: proto.String(content)}}}
}

func requestMsg(t *testing.T, id string) []byte {
	t.Helper()
	msg, err := protocol.EncodeRequest(id, logRequest())
	require.NoError(t, err)
	return msg
}

func cancelMsg(t *testing.T, id string) []byte {
	t.Helper()
	msg, err := protocol.EncodeCancel(id, "Cancelled", "")
	require.NoError(t, err)
	return msg
}

func resultMsg(t *testing.T, id string, code protocol.Code) []byte {
	t.Helper()
	msg, err := protocol.EncodeResult(id, code, "")
	require.NoError(t, err)
	return msg
}

func chunkMsg(t *testing.T, id, content string) []byte {
	t.Helper()
	msg, err := protocol.EncodeResponse(id, logChunk(content))
	require.NoError(t, err)
	return msg
}

// rawEnvelope builds wire bytes directly, for the shapes the encoders refuse
// to compose.
func rawEnvelope(version uint64, id string, body ...[]byte) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, version)
	out = protowire.AppendTag(out, 2, protowire.BytesType)
	out = protowire.AppendString(out, id)
	for _, b := range body {
		out = append(out, b...)
	}
	return out
}

func rawField(num protowire.Number, sub []byte) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendBytes(b, sub)
}

// futureArmRequest is a well-formed request naming an operation this build
// does not implement.
func futureArmRequest(id string) []byte {
	return rawEnvelope(uint64(protocol.Version), id, rawField(3, rawField(9, nil)))
}

// recv returns the next application message the endpoint sent. Every message
// this endpoint sends must be a BINARY frame, so that is asserted here rather
// than in one test: a TEXT frame anywhere would fail the whole suite.
func (h *harness) recv(t *testing.T) *protocol.Envelope {
	t.Helper()
	select {
	case ev, ok := <-h.events:
		require.True(t, ok, "peer read loop ended before a message arrived")
		require.NoError(t, ev.err)
		require.Equal(t, websocket.BinaryMessage, ev.msgType,
			"one envelope travels in one BINARY message")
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
		t.Fatalf("expected no message, but received a %s for %s", ev.env.Kind, ev.env.RequestID)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestUnimplementedArmIsRefusedOnce(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	h.send(t, requestMsg(t, "r1"))

	env := h.recv(t)
	require.True(env.IsTerminal())
	require.Equal("r1", env.RequestID)
	require.Equal(protocol.CodeMethodNotSupported, env.Result().GetCode())

	// Exactly one result, and the link and its siblings are untouched.
	h.expectNoMessage(t)
}

func TestRequestForUnimplementedArmDoesNotInspectItsBody(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// The arm is one this build has no field for, so its body is a shape this
	// endpoint could not validate. Because the arm is resolved first, the
	// request is still refused with MethodNotSupported rather than reported
	// as a malformed request.
	h.send(t, futureArmRequest("r1"))

	env := h.recv(t)
	require.Equal(protocol.CodeMethodNotSupported, env.Result().GetCode())
}

func TestHandlerStreamsDataThenResult(t *testing.T) {
	require := require.New(t)

	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			_ = out.Data(logChunk("one"))
			_ = out.Data(logChunk("two"))
			_ = out.Result(protocol.CodeOK, "")
		},
	})

	h.send(t, requestMsg(t, "r1"))

	first := h.recv(t)
	require.False(first.IsTerminal())
	second := h.recv(t)
	require.False(second.IsTerminal())

	// The result arrives behind the request's data, never dispatched around it.
	last := h.recv(t)
	require.True(last.IsTerminal())
	require.Equal(protocol.CodeOK, last.Result().GetCode())
}

func TestConcurrentRequestsKeepTheirOwnOutputUnderBackpressure(t *testing.T) {
	// A burst large enough to block on its own output queue, running beside a
	// sibling. The ordering the writer's rotation imposes between the two is
	// asserted deterministically in TestSendQueuesRotateBetweenRequests; what
	// this case adds is that the same discipline over a real connection
	// delivers each request's content, in its own order, to its own
	// identifier -- a sibling is neither lost nor merged into the burst.
	require := require.New(t)

	const burst = protocol.RequestOutputQueueCapacity * 3

	started := make(chan string, 2)
	release := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			started <- req.ID
			<-release

			if req.ID == "busy" {
				for i := 0; i < burst; i++ {
					if err := out.Data(logChunk(fmt.Sprintf("busy-%d", i))); err != nil {
						break
					}
				}
				_ = out.Result(protocol.CodeOK, "")
				return
			}
			_ = out.Data(logChunk("quiet-0"))
			_ = out.Result(protocol.CodeOK, "")
		},
	})

	h.send(t, requestMsg(t, "busy"))
	h.send(t, requestMsg(t, "quiet"))
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(testTimeout):
			t.Fatal("both handlers did not start")
		}
	}
	close(release)

	content := map[string][]string{}
	outcomes := map[string]protocol.Code{}
	for len(outcomes) < 2 {
		env := h.recv(t)
		if env.IsTerminal() {
			outcomes[env.RequestID] = env.Result().GetCode()
			continue
		}
		content[env.RequestID] = append(content[env.RequestID], env.LogChunk().GetContent())
	}

	require.Equal(protocol.CodeOK, outcomes["busy"])
	require.Equal(protocol.CodeOK, outcomes["quiet"])
	require.Equal([]string{"quiet-0"}, content["quiet"],
		"the sibling's content must be neither lost nor merged into the burst")

	require.Len(content["busy"], burst)
	for i, got := range content["busy"] {
		require.Equal(fmt.Sprintf("busy-%d", i), got,
			"a request's own output keeps its order under backpressure")
	}
}

func TestHandlerReturningWithoutResultStillFixesAnOutcome(t *testing.T) {
	require := require.New(t)

	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {},
	})

	h.send(t, requestMsg(t, "r1"))

	env := h.recv(t)
	require.True(env.IsTerminal())
	require.Equal(protocol.CodeRetrievalFailed, env.Result().GetCode())
}

func TestCancelStopsOneRequestAndLeavesTheLinkOpen(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
			_ = out.Result(protocol.CodeCancelled, "cancelled by peer")
		},
	})

	h.send(t, requestMsg(t, "r1"))
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	h.send(t, cancelMsg(t, "r1"))

	env := h.recv(t)
	require.Equal(protocol.CodeCancelled, env.Result().GetCode())

	// The link is still usable: a new request is still answered.
	h.send(t, futureArmRequest("r2"))
	next := h.recv(t)
	require.Equal("r2", next.RequestID)
	require.Equal(protocol.CodeMethodNotSupported, next.Result().GetCode())
}

func TestCancelForUnknownIdentifierIsDroppedIdempotently(t *testing.T) {
	h := newHarness(t, nil)

	h.send(t, cancelMsg(t, "never-existed"))

	// A drop is silent on the wire: never answered with a result, a cancel
	// or an error.
	h.expectNoMessage(t)
}

func TestStaleDuplicateRequestIsDroppedRatherThanAnsweredTwice(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	h.send(t, requestMsg(t, "r1"))
	first := h.recv(t)
	require.Equal(protocol.CodeMethodNotSupported, first.Result().GetCode())

	// The identifier is now in the recently-completed set.
	h.send(t, requestMsg(t, "r1"))
	h.expectNoMessage(t)
}

func TestDuplicateLiveIdentifierFailsTheLink(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
		},
	})

	h.send(t, requestMsg(t, "r1"))
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	// No identifier is recycled to resolve the collision: the link fails.
	h.send(t, requestMsg(t, "r1"))

	require.Equal(websocket.ClosePolicyViolation, h.expectClose(t))
}

func TestUnattributableMessageFailsTheLink(t *testing.T) {
	testCases := []struct {
		name      string
		raw       []byte
		closeCode int
	}{
		{
			name:      "When the envelope version is not 1 it should close with a protocol error",
			raw:       rawEnvelope(2, "r1", rawField(5, nil)),
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the request id is missing it should close with a protocol error",
			raw:       rawEnvelope(uint64(protocol.Version), "", rawField(5, nil)),
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the envelope carries no body it should close with a protocol error",
			raw:       rawEnvelope(uint64(protocol.Version), "r1"),
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the bytes are not a protobuf message it should close with a protocol error",
			raw:       []byte{0xff, 0xff, 0xff, 0xff},
			closeCode: websocket.CloseProtocolError,
		},
		{
			name:      "When the envelope sets two body arms it should close with a protocol error",
			raw:       rawEnvelope(uint64(protocol.Version), "r1", rawField(3, rawField(2, nil)), rawField(5, nil)),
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

func TestTextMessageFailsTheLink(t *testing.T) {
	// The earlier JSON preview of this subprotocol negotiates the same token
	// and sends TEXT. It does not interoperate, and the mismatch surfaces on
	// the first message rather than as a partially understood session.
	require := require.New(t)
	h := newHarness(t, nil)

	require.NoError(h.peer.WriteMessage(websocket.TextMessage,
		[]byte(`{"v":1,"kind":"cancel","origin":"agent","id":"r1"}`)))

	require.Equal(websocket.CloseProtocolError, h.expectClose(t))
}

func TestOversizeMessageFailsTheLinkWithMessageTooBig(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// The read limit is link-scoped: the library sends 1009 and the
	// connection ends, rather than one request failing.
	oversize := make([]byte, int(protocol.MaxMessageBytes)+1024)
	require.NoError(h.peer.WriteMessage(websocket.BinaryMessage, oversize))

	require.Equal(websocket.CloseMessageTooBig, h.expectClose(t))
}

func TestResponseNamingARequestThisEndpointIsServingIsDropped(t *testing.T) {
	// Direction is established by which map holds the identifier, not by
	// anything the message asserts. A response naming a request this endpoint
	// is serving for the peer must never be delivered into it: that would
	// hand one request's data to another.
	require := require.New(t)

	started := make(chan struct{})
	cancelled := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			_ = out.Result(protocol.CodeCancelled, "")
		},
	})

	h.send(t, requestMsg(t, "r1"))
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	// A well-formed response naming the request now running on this endpoint.
	h.send(t, chunkMsg(t, "r1", "not yours"))

	h.expectNoMessage(t)
	select {
	case <-cancelled:
		t.Fatal("a response disturbed a request this endpoint is serving")
	default:
	}

	require.Equal(uint64(1), h.endpoint(t).Counters().DroppedWrongDirection.Load())
}

func TestCancelNamingARequestThisEndpointOriginatedIsDropped(t *testing.T) {
	// The mirror of the rule above: a peer does not get to stop work this
	// endpoint asked for by naming it in a cancel.
	require := require.New(t)

	h := newHarness(t, nil)
	e := h.endpoint(t)

	o, err := e.Originate("mine-1", logRequest())
	require.NoError(err)

	// Drain the request the endpoint just sent.
	sent := h.recv(t)
	require.Equal("mine-1", sent.RequestID)
	require.Equal(protocol.KindRequest, sent.Kind)

	h.send(t, cancelMsg(t, "mine-1"))

	h.expectNoMessage(t)
	select {
	case ev := <-o.Events():
		t.Fatalf("the originated request was disturbed by a peer cancel: terminal=%v", ev.IsTerminal())
	case <-time.After(250 * time.Millisecond):
	}

	require.Equal(uint64(1), e.Counters().DroppedWrongDirection.Load())
}

func TestResultNamingAnUnknownRequestIsDropped(t *testing.T) {
	h := newHarness(t, nil)

	// A result naming a request this endpoint never originated: dropped and
	// counted, never answered, so no error can bounce between peers.
	h.send(t, resultMsg(t, "never", protocol.CodeOK))

	h.expectNoMessage(t)
}

func TestMalformedRequestIsAnsweredAndLeavesTheLinkOpen(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, nil)

	// An unknown member beside a recognised arm is attributable, so it fails
	// only this request -- and because the offending message is a request,
	// its requester is answered rather than left waiting.
	h.send(t, rawEnvelope(uint64(protocol.Version), "r1",
		rawField(3, append(rawField(2, rawField(1, nil)), rawField(9, nil)...))))

	env := h.recv(t)
	require.True(env.IsTerminal())
	require.Equal("r1", env.RequestID)
	require.Equal(protocol.CodeRetrievalFailed, env.Result().GetCode())

	// Exactly one answer, and the link still works.
	h.send(t, requestMsg(t, "r2"))
	next := h.recv(t)
	require.Equal("r2", next.RequestID)
	require.Equal(protocol.CodeMethodNotSupported, next.Result().GetCode())
}

func TestMalformedResponderMessageIsNotAnswered(t *testing.T) {
	h := newHarness(t, nil)

	// A malformed response names a request this endpoint never originated.
	// A response is never replied to, which is what makes an error loop
	// between two peers structurally impossible.
	h.send(t, rawEnvelope(uint64(protocol.Version), "r1",
		rawField(4, append(rawField(1, nil), rawField(9, nil)...))))

	h.expectNoMessage(t)
}

func TestShutdownFailsRunningRequestsBeforeClosing(t *testing.T) {
	require := require.New(t)

	started := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(started)
			<-ctx.Done()
			_ = out.Result(protocol.CodeRetrievalFailed, "endpoint is shutting down")
		},
	})

	h.send(t, requestMsg(t, "r1"))
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	h.stop()

	// The per-request result arrives before the Close frame: the link is the
	// only way to deliver it, so closing first would lose it.
	env := h.recv(t)
	require.True(env.IsTerminal())
	require.Equal("r1", env.RequestID)
	require.Equal(protocol.CodeRetrievalFailed, env.Result().GetCode())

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
	a := requestKey("a")
	b := requestKey("b")
	c := requestKey("c")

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
	k := requestKey("x")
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
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey("drain-data")
	st := &requestState{}
	r := &responder{endpoint: e, key: key, state: st}

	// Data before draining succeeds.
	require.NoError(r.Data(logChunk("ok")))

	// Set draining.
	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	// Data after draining fails cleanly.
	err := r.Data(logChunk("late"))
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
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey("drain-result")
	st := &requestState{}

	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	resErr := e.sendResultOnce(key, st, protocol.CodeOK, "")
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
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey("pre-cutoff")
	st := &requestState{}

	// Not draining — pre-cutoff result should succeed.
	resErr := e.sendResultOnce(key, st, protocol.CodeOK, "")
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
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.linkCtx, e.linkCancel = context.WithCancel(ctx)

	key := requestKey("data-after-result")
	st := &requestState{}
	r := &responder{endpoint: e, key: key, state: st}

	// Commit a result first.
	require.NoError(e.sendResultOnce(key, st, protocol.CodeOK, ""))

	// Data after committed result must be rejected.
	err := r.Data(logChunk("late"))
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
	key := requestKey("full-q")
	for i := 0; i < protocol.RequestOutputQueueCapacity; i++ {
		require.NoError(e.out.offer(key, []byte("fill"), protocol.RequestOutputQueueCapacity, false))
	}
	st := &requestState{}

	resErr := e.sendResultOnce(key, st, protocol.CodeOK, "")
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
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(handlerStarted)
			<-ctx.Done()
			// Handler sends its result after cancellation, then returns.
			_ = out.Result(protocol.CodeRetrievalFailed, "shutting down")
			close(handlerReturned)
		},
	})

	h.send(t, requestMsg(t, "r1"))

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
	require.True(env.IsTerminal())
	require.Equal("r1", env.RequestID)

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

func TestMalformedResponseCannotCancelWorkThisEndpointIsServing(t *testing.T) {
	// Direction isolation is enforced on the error path as well as the happy
	// path. A malformed response is still attributable, which is precisely
	// the path that would otherwise reach the named request and cancel work
	// the sender has no standing to touch.
	require := require.New(t)

	handlerStarted := make(chan struct{})
	handlerCancelled := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			close(handlerStarted)
			<-ctx.Done()
			close(handlerCancelled)
			_ = out.Result(protocol.CodeRetrievalFailed, "cancelled")
		},
	})

	h.send(t, requestMsg(t, "r1"))
	select {
	case <-handlerStarted:
	case <-time.After(testTimeout):
		t.Fatal("handler did not start")
	}

	// A response naming r1 -- the request now running on this endpoint --
	// carrying an unknown member beside its arm, so it decodes to a
	// request-scoped violation attributed to that same identifier.
	h.send(t, rawEnvelope(uint64(protocol.Version), "r1",
		rawField(4, append(rawField(2, nil), rawField(9, nil)...))))

	// Nothing is answered -- a malformed response is never replied to -- and
	// the link stays open.
	h.expectNoMessage(t)

	select {
	case <-handlerCancelled:
		t.Fatal("a response in the wrong direction cancelled the active request")
	default:
	}

	counters := h.endpoint(t).Counters()
	require.Equal(uint64(1), counters.RequestViolations.Load(), "the message must be seen as a request violation")
	require.Equal(uint64(1), counters.DroppedWrongDirection.Load(), "the violation must be dropped for naming the other direction")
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
			active:     map[requestKey]*requestState{},
			originated: map[requestKey]*Originated{},
			completed:  newRingSet(16),
			// Room for the request and the cancel; nothing drains it.
			out:    newSendQueues(),
			pongCh: make(chan pongObservation, 1),
		}
		e.linkCtx, e.linkCancel = context.WithCancel(context.Background())

		o, err := e.Originate("req-1", logRequest())
		require.NoError(err)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = o.Cancel("Cancelled", "local cancel")
		}()
		go func() {
			defer wg.Done()
			o.offer(&protocol.Envelope{
				Kind:      protocol.KindResponse,
				RequestID: "req-1",
				Response: &wirepb.Response{Kind: &wirepb.Response_Result{
					Result: &wirepb.Result{Code: protocol.CodeOK}}},
			})
		}()
		wg.Wait()

		// Draining to completion also proves the channel was closed exactly
		// once: a second close would have panicked already.
		results := 0
		for ev := range o.Events() {
			require.True(ev.IsTerminal(), "only the terminal event may be delivered here")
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

			key := requestKey("refused-1")
			// Exactly as the reader does it: decide and admit under the
			// lock, then report the outcome once it is released.
			e.mu.Lock()
			admitErr := e.admitResultLocked(key, protocol.CodeRetrievalFailed, "endpoint is shutting down")
			e.mu.Unlock()
			e.reportResultAdmission(key, admitErr)

			if tc.queued {
				env := dequeueEnvelope(t, e)
				require.True(env.IsTerminal())
				require.Equal(string(key), env.RequestID)
				require.Equal(protocol.CodeRetrievalFailed, env.Result().GetCode())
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

	key := requestKey("late-1")
	lv := e.dispatchRequest(&protocol.Envelope{
		Kind:      protocol.KindRequest,
		RequestID: string(key),
		Arm:       protocol.ArmLog,
		Request:   logRequest(),
	})
	require.Nil(lv, "a refusal must never fail the link")

	env := dequeueEnvelope(t, e)
	require.True(env.IsTerminal())
	require.Equal(string(key), env.RequestID)
	require.Equal(protocol.CodeRetrievalFailed, env.Result().GetCode())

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
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			resultErr <- out.Result(protocol.CodeOK, "done")
		},
	})

	h.send(t, requestMsg(t, "r1"))

	env := h.recv(t)
	require.True(env.IsTerminal())
	require.Equal("r1", env.RequestID)
	require.Equal(protocol.CodeOK, env.Result().GetCode())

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

	admitted, err := e.Originate("before-teardown", logRequest())
	require.NoError(err)

	e.failAllActive()

	ev, ok := <-admitted.Events()
	require.True(ok, "an admitted request must be failed explicitly, never left open")
	require.True(ev.IsTerminal())
	require.Equal(protocol.CodeRetrievalFailed, ev.Result().GetCode())
	_, more := <-admitted.Events()
	require.False(more, "the channel closes after the terminal event")

	_, err = e.Originate("after-teardown", logRequest())
	require.Error(err, "admission must be refused once teardown has begun")

	e.mu.Lock()
	_, leaked := e.originated[requestKey("after-teardown")]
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

	o, err := e.Originate("cancel-after-cutoff", logRequest())
	require.NoError(err)
	// Drop the request message so only the cancel can be observed.
	require.NotNil(dequeueEnvelope(t, e))

	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()

	cancelErr := o.Cancel("Cancelled", "giving up")
	require.ErrorIs(cancelErr, errLinkClosed, "the cancel must be refused after the cutoff")
	requireNothingQueued(t, e)

	// Local completion is preserved regardless: one terminal event, then
	// the channel closes.
	ev, ok := <-o.Events()
	require.True(ok, "the request must still complete locally")
	require.True(ev.IsTerminal())
	require.Equal(protocol.CodeCancelled, ev.Result().GetCode())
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

			key := requestKey("repeat-1")
			st := &requestState{cancel: func() {}, done: make(chan struct{})}
			st.resultSent.Store(tc.resultSent)
			e.mu.Lock()
			e.active[key] = st
			e.mu.Unlock()

			lv := e.dispatchRequest(&protocol.Envelope{
				Kind:      protocol.KindRequest,
				RequestID: string(key),
				Arm:       protocol.ArmLog,
				Request:   logRequest(),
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
				// A terminal result and a non-terminal chunk share the
				// response kind on the wire, so the label is taken from
				// terminality rather than from the kind.
				label := string(env.Kind)
				if env.IsTerminal() {
					label = "result"
				}
				r.order = append(r.order, label+":"+env.RequestID)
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
		key := requestKey("refused-race")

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
				Kind:      protocol.KindRequest,
				RequestID: string(key),
				Arm:       protocol.ArmLog,
				Request:   logRequest(),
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
				return indexOf(r.recorded(), "result:"+string(key)) >= 0
			}, 2*time.Second, time.Millisecond, "an admitted refusal must reach the writer: %v", r.recorded())
		} else {
			dropped++
			require.Equal(-1, indexOf(r.recorded(), "result:"+string(key)), "a dropped refusal must never be queued")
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
	o, err := r.Endpoint.Originate("before-barrier", logRequest())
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
	require.True(ev.IsTerminal())
	require.Equal(protocol.CodeRetrievalFailed, ev.Result().GetCode())
	_, more := <-o.Events()
	require.False(more, "the channel closes after the terminal event")

	// Past the cutoff nothing new is admitted, so nothing can appear
	// after the barrier.
	_, err = r.Endpoint.Originate("after-barrier", logRequest())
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
		active:     map[requestKey]*requestState{},
		originated: map[requestKey]*Originated{},
		completed:  newRingSet(16),
		out:        newSendQueues(),
		pongCh:     make(chan pongObservation, 1),
	}
	e.linkCtx, e.linkCancel = context.WithCancel(context.Background())
	defer e.linkCancel()

	key := requestKey("full-race")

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
		_ = r.Result(protocol.CodeOK, "done")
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

func TestInterleavedRequestsKeepTheirOwnOutputAndOutcome(t *testing.T) {
	// Two logical requests share one connection and one identifier
	// namespace. Their output interleaves on the wire, so the only thing
	// keeping them apart is the request id on every message.
	require := require.New(t)

	release := make(chan string)
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			id := req.ID
			for i := 0; i < 2; i++ {
				select {
				case <-release:
				case <-ctx.Done():
					_ = out.Result(protocol.CodeCancelled, "")
					return
				}
				if err := out.Data(logChunk(id + "-chunk")); err != nil {
					return
				}
			}
			_ = out.Result(protocol.CodeOK, id+"-done")
		},
	})

	h.send(t, requestMsg(t, "alpha"))
	h.send(t, requestMsg(t, "beta"))

	// Drive both handlers one step at a time so their chunks interleave.
	for i := 0; i < 4; i++ {
		select {
		case release <- "go":
		case <-time.After(testTimeout):
			t.Fatal("handlers did not consume the release")
		}
	}

	byID := map[string][]string{}
	outcomes := map[string]protocol.Code{}
	for len(outcomes) < 2 {
		env := h.recv(t)
		require.Equal(protocol.KindResponse, env.Kind)
		if env.IsTerminal() {
			outcomes[env.RequestID] = env.Result().GetCode()
			require.Equal(env.RequestID+"-done", env.Result().GetMessage())
			continue
		}
		byID[env.RequestID] = append(byID[env.RequestID], env.LogChunk().GetContent())
	}

	require.Equal(protocol.CodeOK, outcomes["alpha"])
	require.Equal(protocol.CodeOK, outcomes["beta"])
	require.Equal([]string{"alpha-chunk", "alpha-chunk"}, byID["alpha"],
		"every chunk must carry the id of the request that produced it")
	require.Equal([]string{"beta-chunk", "beta-chunk"}, byID["beta"])
}

func TestCancellingOneInterleavedRequestLeavesItsSiblingRunning(t *testing.T) {
	// A cancel is per request and never touches the link: the sibling keeps
	// running and reaches its own outcome, and the connection stays open.
	require := require.New(t)

	started := make(chan string, 2)
	finish := make(chan struct{})
	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			started <- req.ID
			select {
			case <-ctx.Done():
				_ = out.Result(protocol.CodeCancelled, req.ID+"-cancelled")
			case <-finish:
				_ = out.Result(protocol.CodeOK, req.ID+"-done")
			}
		},
	})

	h.send(t, requestMsg(t, "doomed"))
	h.send(t, requestMsg(t, "survivor"))
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(testTimeout):
			t.Fatal("both handlers did not start")
		}
	}

	h.send(t, cancelMsg(t, "doomed"))

	first := h.recv(t)
	require.True(first.IsTerminal())
	require.Equal("doomed", first.RequestID)
	require.Equal(protocol.CodeCancelled, first.Result().GetCode())

	close(finish)

	second := h.recv(t)
	require.True(second.IsTerminal())
	require.Equal("survivor", second.RequestID)
	require.Equal(protocol.CodeOK, second.Result().GetCode())
}

func TestEveryMessageOnTheWireIsABinaryEnvelope(t *testing.T) {
	// recv asserts the frame type on every message the suite reads; this
	// case drives both a non-terminal response and a terminal one through it
	// so each is covered by that assertion.
	require := require.New(t)

	h := newHarness(t, map[protocol.Arm]Handler{
		protocol.ArmLog: func(ctx context.Context, req *Request, out Responder) {
			_ = out.Data(logChunk("one"))
			_ = out.Result(protocol.CodeOK, "")
		},
	})

	h.send(t, requestMsg(t, "r1"))

	chunk := h.recv(t)
	require.Equal(protocol.KindResponse, chunk.Kind)
	require.False(chunk.IsTerminal())

	last := h.recv(t)
	require.True(last.IsTerminal())
}
