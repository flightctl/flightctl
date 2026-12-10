package agentlink

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// testTimeout bounds every wait here. Nothing in these tests depends on a
// timer firing, so reaching it is a failure rather than slowness.
const testTimeout = 10 * time.Second

func discardLog() logrus.FieldLogger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

// agentPeer is the far end of a link: it reads envelopes and answers them as
// an agent would.
type agentPeer struct {
	conn     *websocket.Conn
	received chan *protocol.Envelope
}

// linkPair stands up one live link and returns the service-side endpoint
// together with the agent peer on the other end of it.
func linkPair(t *testing.T) (*link.Endpoint, *agentPeer) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ready := make(chan *link.Endpoint, 1)
	upgrader := websocket.Upgrader{Subprotocols: []string{protocol.Subprotocol}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = link.Serve(ctx, conn, link.Config{
			Role:      protocol.RoleService,
			Log:       discardLog(),
			OnConnect: func(e *link.Endpoint) { ready <- e },
		})
	}))
	t.Cleanup(srv.Close)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	peer := &agentPeer{conn: conn, received: make(chan *protocol.Envelope, 32)}
	go func() {
		defer close(peer.received)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			env, err := protocol.Decode(data)
			if err != nil {
				continue
			}
			peer.received <- env
		}
	}()

	select {
	case endpoint := <-ready:
		return endpoint, peer
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the link to come up")
		return nil, nil
	}
}

// logRequest is the one arm this stack dispatches. Tests that only need
// "some well-formed request" use it.
func logRequest() *wirepb.Request {
	return &wirepb.Request{Kind: &wirepb.Request_Log{Log: &wirepb.LogRequest{
		Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}},
	}}}
}

// awaitRequest returns the next request envelope the service sent.
func (p *agentPeer) awaitRequest(t *testing.T) *protocol.Envelope {
	t.Helper()
	for {
		select {
		case env, ok := <-p.received:
			require.True(t, ok, "the link closed before a request arrived")
			if env.Kind == protocol.KindRequest {
				return env
			}
		case <-time.After(testTimeout):
			t.Fatal("timed out waiting for a request on the link")
			return nil
		}
	}
}

func (p *agentPeer) sendData(t *testing.T, id string, content string) {
	t.Helper()
	raw, err := protocol.EncodeResponse(id, &wirepb.Response{Kind: &wirepb.Response_Log{
		Log: &wirepb.LogResponse{Content: proto.String(content)}}})
	require.NoError(t, err)
	require.NoError(t, p.conn.WriteMessage(websocket.BinaryMessage, raw))
}

func (p *agentPeer) sendResult(t *testing.T, id string, code protocol.Code) {
	t.Helper()
	raw, err := protocol.EncodeResult(id, code, "")
	require.NoError(t, err)
	require.NoError(t, p.conn.WriteMessage(websocket.BinaryMessage, raw))
}

// collect drains a session until its terminal record and returns everything
// it produced.
func collect(t *testing.T, s *Session) []Record {
	t.Helper()
	var out []Record
	for {
		select {
		case rec, ok := <-s.Records():
			if !ok {
				return out
			}
			out = append(out, rec)
			if rec.Terminal() {
				// Drain to the close so the session's goroutine has finished.
				for range s.Records() {
				}
				return out
			}
		case <-time.After(testTimeout):
			t.Fatalf("timed out waiting for a record; collected %d so far", len(out))
			return out
		}
	}
}

func TestHolder(t *testing.T) {
	holder := NewHolder()
	endpointA := &link.Endpoint{}
	endpointB := &link.Endpoint{}

	t.Run("When a link is held it should resolve only under its own linkId", func(t *testing.T) {
		remove := holder.Add(testOrg, testDevice, "link-1", endpointA)
		t.Cleanup(remove)

		got, ok := holder.Lookup(testOrg, testDevice, "link-1")
		require.True(t, ok)
		assert.Same(t, endpointA, got)

		_, ok = holder.Lookup(testOrg, testDevice, "link-2")
		assert.False(t, ok, "a different linkId must not resolve to the current connection")
	})

	t.Run("When another organization asks for the same device name it should not resolve", func(t *testing.T) {
		remove := holder.Add(testOrg, testDevice, "link-1", endpointA)
		t.Cleanup(remove)

		other := uuid.MustParse("3fa85f64-5717-4562-b3fc-2c963f66afa6")
		_, ok := holder.Lookup(other, testDevice, "link-1")
		assert.False(t, ok, "a link registered in one organization must not be reachable from another")
	})

	t.Run("When a superseded link is removed it should not unregister its replacement", func(t *testing.T) {
		removeOld := holder.Add(testOrg, testDevice, "link-old", endpointA)
		holder.Add(testOrg, testDevice, "link-new", endpointB)

		// The old connection drains and removes itself afterwards.
		removeOld()

		got, ok := holder.Lookup(testOrg, testDevice, "link-new")
		require.True(t, ok, "the replacement registration must survive the old link closing")
		assert.Same(t, endpointB, got)
	})
}

func TestDispatcherLocalPath(t *testing.T) {
	ctx := context.Background()
	kv := newMemKV()
	holder := NewHolder()
	registry := NewRegistry(kv, "replica-a", discardLog())
	dispatcher := NewDispatcher(kv, registry, holder, "replica-a", discardLog())

	endpoint, peer := linkPair(t)
	lease, err := registry.Register(ctx, testOrg, testDevice, "link-1")
	require.NoError(t, err)
	t.Cleanup(holder.Add(testOrg, testDevice, lease.LinkID(), endpoint))

	session, err := dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.NoError(t, err)

	assert.True(t, session.Local, "a request for a link this process holds must skip the forwarding hop")
	assert.Equal(t, 0, kv.streamLen(requestStreamKey("replica-a")),
		"the local path must publish nothing to the request stream")
	assert.Equal(t, 0, kv.streamLen(responseKey(testOrg, testDevice, session.RequestID)),
		"the local path must create no response key")

	req := peer.awaitRequest(t)
	assert.Equal(t, session.RequestID, req.RequestID, "the envelope id must be the one request identifier")
	peer.sendData(t, req.RequestID, "hello")
	peer.sendResult(t, req.RequestID, protocol.CodeOK)

	records := collect(t, session)
	require.Len(t, records, 2)
	assert.Equal(t, RecordData, records[0].Kind)
	assert.JSONEq(t, `{"log":{"content":"hello"}}`, string(records[0].Payload))
	require.True(t, records[1].Terminal())
	assert.Equal(t, protocol.CodeOK, records[1].Status.ResultCode())
}

func TestDispatcherLocalPathIgnoresStaleRegistration(t *testing.T) {
	// The registration names this replica, but the connection it names is not
	// one this process holds. Starting the request on whatever link happens
	// to be current instead would run it on a connection it was never
	// authorized against.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	kv := newMemKV()
	holder := NewHolder()
	registry := NewRegistry(kv, "replica-a", discardLog())
	dispatcher := NewDispatcher(kv, registry, holder, "replica-a", discardLog())

	endpoint, _ := linkPair(t)
	t.Cleanup(holder.Add(testOrg, testDevice, "link-current", endpoint))

	_, err := registry.Register(ctx, testOrg, testDevice, "link-stale")
	require.NoError(t, err)

	_, err = dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDeviceUnreachable),
		"a stale registration must not resolve to a different connection, got %v", err)
}

func TestDispatcherUnreachableDevice(t *testing.T) {
	kv := newMemKV()
	registry := NewRegistry(kv, "replica-a", discardLog())
	dispatcher := NewDispatcher(kv, registry, NewHolder(), "replica-a", discardLog())

	// The budget is the only thing bounding this wait, so the context is
	// what keeps the test quick; both outcomes mean the same thing here.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	_, err := dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrDeviceUnreachable) || errors.Is(err, context.DeadlineExceeded),
		"a device with no registration must not start a request, got %v", err)
}

// forwardedFixture wires a serving replica and a separate owner replica over
// one shared KV, which is the whole point of the forwarded path.
type forwardedFixture struct {
	kv         *memKV
	dispatcher *Dispatcher
	owner      *Owner
	holder     *Holder
	registry   *Registry
	peer       *agentPeer
	linkID     string
}

func newForwardedFixture(t *testing.T) *forwardedFixture {
	t.Helper()
	ctx := context.Background()

	kv := newMemKV()
	ownerHolder := NewHolder()

	// The owner replica holds the link and registers it.
	ownerRegistry := NewRegistry(kv, testOwnerReplica, discardLog())
	endpoint, peer := linkPair(t)
	lease, err := ownerRegistry.Register(ctx, testOrg, testDevice, testLinkID)
	require.NoError(t, err)
	t.Cleanup(ownerHolder.Add(testOrg, testDevice, lease.LinkID(), endpoint))

	// The serving replica holds no link at all.
	servingRegistry := NewRegistry(kv, testServing, discardLog())
	dispatcher := NewDispatcher(kv, servingRegistry, NewHolder(), testServing, discardLog())
	owner := NewOwner(kv, ownerHolder, testOwnerReplica, discardLog())

	return &forwardedFixture{
		kv:         kv,
		dispatcher: dispatcher,
		owner:      owner,
		holder:     ownerHolder,
		registry:   ownerRegistry,
		peer:       peer,
		linkID:     lease.LinkID(),
	}
}

func (f *forwardedFixture) runOwner(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.owner.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(testTimeout):
			t.Error("the owner did not stop consuming")
		}
	})
}

func TestDispatcherForwardedPath(t *testing.T) {
	f := newForwardedFixture(t)
	f.runOwner(t)

	ctx := context.Background()
	session, err := f.dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.NoError(t, err)
	assert.False(t, session.Local, "a link held by another replica must be reached by forwarding")

	req := f.peer.awaitRequest(t)
	assert.Equal(t, session.RequestID, req.RequestID,
		"the requestId allocated by the serving replica must be the envelope id the agent sees")

	f.peer.sendData(t, req.RequestID, "one")
	f.peer.sendData(t, req.RequestID, "two")
	f.peer.sendResult(t, req.RequestID, protocol.CodeOK)

	records := collect(t, session)
	require.Len(t, records, 3, "content records must arrive in order ahead of the terminal record")
	assert.JSONEq(t, `{"log":{"content":"one"}}`, string(records[0].Payload))
	assert.JSONEq(t, `{"log":{"content":"two"}}`, string(records[1].Payload))
	require.True(t, records[2].Terminal())
	assert.Equal(t, protocol.CodeOK, records[2].Status.ResultCode())
}

func TestForwardedDuplicateDelivery(t *testing.T) {
	f := newForwardedFixture(t)
	ctx := context.Background()

	// Publish one forwarded request by hand so it can be delivered twice,
	// which is exactly what an at-least-once stream may do.
	requestID := uuid.NewString()
	require.NoError(t, (stateStore{kv: f.kv}).createPending(ctx, RequestState{
		Phase:            PhasePending,
		RequestID:        requestID,
		OrgID:            testOrg.String(),
		DeviceName:       testDevice,
		ServingReplicaID: testServing,
	}))

	req := &ForwardedRequest{
		RequestID:        requestID,
		OrgID:            testOrg,
		DeviceName:       testDevice,
		LinkID:           f.linkID,
		ServingReplicaID: testServing,
		Request:          mustEncodeLinkRequest(t),
	}

	f.owner.start(ctx, req)
	first := f.peer.awaitRequest(t)
	require.Equal(t, requestID, first.RequestID)

	key := responseKey(testOrg, testDevice, requestID)
	acceptedAfterFirst := f.kv.streamLen(key)

	// The same entry is delivered again.
	f.owner.start(ctx, req)

	assert.Equal(t, acceptedAfterFirst, f.kv.streamLen(key),
		"a duplicate delivery must write no second acceptance record")

	state, _, err := (stateStore{kv: f.kv}).read(ctx, requestID)
	require.NoError(t, err)
	assert.Equal(t, PhaseClaimed, state.Phase)

	// Nothing further reaches the agent: the only request on the link is the
	// first one, so finishing it must drain the peer completely.
	f.peer.sendResult(t, first.RequestID, protocol.CodeOK)

	select {
	case env, ok := <-f.peer.received:
		if ok && env.Kind == protocol.KindRequest {
			t.Fatalf("a duplicate delivery started a second request: %s", env.RequestID)
		}
	case <-time.After(500 * time.Millisecond):
	}
}

func TestForwardedRefusalWhenLinkMoved(t *testing.T) {
	f := newForwardedFixture(t)
	ctx := context.Background()

	requestID := uuid.NewString()
	require.NoError(t, (stateStore{kv: f.kv}).createPending(ctx, RequestState{
		Phase:            PhasePending,
		RequestID:        requestID,
		OrgID:            testOrg.String(),
		DeviceName:       testDevice,
		ServingReplicaID: testServing,
	}))

	// The request names a connection this owner does not hold.
	f.owner.start(ctx, &ForwardedRequest{
		RequestID:        requestID,
		OrgID:            testOrg,
		DeviceName:       testDevice,
		LinkID:           "link-that-moved",
		ServingReplicaID: testServing,
		Request:          mustEncodeLinkRequest(t),
	})

	entries, err := f.kv.StreamRead(ctx, responseKey(testOrg, testDevice, requestID), "0", 0, 0)
	require.NoError(t, err)
	require.Len(t, entries, 1, "a pre-accept refusal must be reported, so the caller may resolve again")

	rec, err := decodeRecord(entries[0].Value)
	require.NoError(t, err)
	assert.Equal(t, RecordRefused, rec.Kind)

	state, _, err := (stateStore{kv: f.kv}).read(ctx, requestID)
	require.NoError(t, err)
	assert.Equal(t, PhasePending, state.Phase, "a refused request must not be left claimed")
}

func TestForwardedRefusalIsRetriedAndCanSucceed(t *testing.T) {
	// A pre-accept refusal is one of only two cases a caller may re-resolve
	// after, so re-resolving must actually be able to succeed. The refusal
	// record from the first attempt lives on the same response key -- the
	// requestId is reused verbatim -- so if it were left there the retry
	// would read it as its own answer and refuse forever.
	f := newForwardedFixture(t)
	ctx := context.Background()

	// The registration names a connection the owner does not hold, so the
	// first delivery is refused.
	stale, err := f.registry.Register(ctx, testOrg, testDevice, "link-not-held")
	require.NoError(t, err)
	_ = stale

	f.runOwner(t)

	submitted := make(chan *Session, 1)
	submitErr := make(chan error, 1)
	go func() {
		s, err := f.dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
		if err != nil {
			submitErr <- err
			return
		}
		submitted <- s
	}()

	// Give the first attempt time to be refused, then put the device back on
	// a link the owner really holds.
	time.Sleep(300 * time.Millisecond)
	_, err = f.registry.Register(ctx, testOrg, testDevice, f.linkID)
	require.NoError(t, err)

	select {
	case err := <-submitErr:
		t.Fatalf("a retried request should have succeeded once the link resolved, got %v", err)
	case session := <-submitted:
		req := f.peer.awaitRequest(t)
		assert.Equal(t, session.RequestID, req.RequestID,
			"a re-resolved request must reuse its original identifier")
		f.peer.sendResult(t, req.RequestID, protocol.CodeOK)

		records := collect(t, session)
		require.NotEmpty(t, records)
		require.True(t, records[len(records)-1].Terminal())
		assert.Equal(t, protocol.CodeOK, records[len(records)-1].Status.ResultCode())
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the retried request")
	}
}

func TestForwardedOrganizationIsolation(t *testing.T) {
	f := newForwardedFixture(t)
	f.runOwner(t)

	other := uuid.MustParse("3fa85f64-5717-4562-b3fc-2c963f66afa6")
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	// The device name is identical; only the organization differs.
	_, err := f.dispatcher.Submit(ctx, other, testDevice, logRequest())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrDeviceUnreachable) || errors.Is(err, context.DeadlineExceeded),
		"a link registered in one organization must not be reachable from another, got %v", err)

	select {
	case env, ok := <-f.peer.received:
		if ok && env.Kind == protocol.KindRequest {
			t.Fatal("a request from another organization reached the device's link")
		}
	case <-time.After(200 * time.Millisecond):
	}
}

func TestForwardedPublicationRejectedAtCapacity(t *testing.T) {
	f := newForwardedFixture(t)
	ctx := context.Background()

	// Fill the owner's inbound stream to its bound. The owner is not running,
	// so nothing drains it.
	key := requestStreamKey(testOwnerReplica)
	for i := 0; i < RequestStreamCapacity; i++ {
		_, accepted, err := f.kv.StreamAddBounded(ctx, key, []byte(`{"filler":true}`), RequestStreamCapacity)
		require.NoError(t, err)
		require.True(t, accepted)
	}

	_, accepted, err := f.kv.StreamAddBounded(ctx, key, []byte(`{"one":"too many"}`), RequestStreamCapacity)
	require.NoError(t, err)
	require.False(t, accepted, "publication must be rejected at the bound rather than trimming")

	submitCtx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	_, err = f.dispatcher.Submit(submitCtx, testOrg, testDevice, logRequest())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrOverloaded,
		"a request that could not be published must fail before it was accepted")

	assert.Equal(t, RequestStreamCapacity, f.kv.streamLen(key),
		"a rejected publication must not have displaced an entry another request is owed")
}

func TestForwardedOwnerLossFailsTheRequest(t *testing.T) {
	f := newForwardedFixture(t)
	f.runOwner(t)

	ctx := context.Background()
	session, err := f.dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.NoError(t, err)

	req := f.peer.awaitRequest(t)
	f.peer.sendData(t, req.RequestID, "before the owner went away")

	// Drain the content record so the reader is caught up, then let the
	// response key's heartbeat-driven TTL lapse, which is what owner loss
	// looks like from the serving replica.
	select {
	case rec := <-session.Records():
		require.Equal(t, RecordData, rec.Kind)
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the first content record")
	}

	f.kv.expire(responseKey(testOrg, testDevice, session.RequestID))

	select {
	case rec, ok := <-session.Records():
		require.True(t, ok, "owner loss must produce a terminal record, not a silent close")
		require.True(t, rec.Terminal())
		assert.Equal(t, protocol.CodeRetrievalFailed, rec.Status.ResultCode(),
			"a request whose owner vanished fails and is never re-resolved onto another owner")
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the owner-loss failure")
	}
}

func TestForwardedCallerDepartureReleasesTheFence(t *testing.T) {
	// Closing a session must remove the request state, because that state is
	// the only signal the owner has that a caller is still there. The
	// cancellation it triggers happens on the owner's orphan-check interval,
	// which is not what this asserts; what matters here is that the signal
	// the owner watches really does go away.
	f := newForwardedFixture(t)
	f.runOwner(t)

	ctx := context.Background()
	session, err := f.dispatcher.Submit(ctx, testOrg, testDevice, logRequest())
	require.NoError(t, err)

	f.peer.awaitRequest(t)

	state := stateStore{kv: f.kv}
	alive, err := state.alive(ctx, session.RequestID)
	require.NoError(t, err)
	require.True(t, alive, "a live caller must hold its request state")

	session.Close()

	alive, err = state.alive(ctx, session.RequestID)
	require.NoError(t, err)
	assert.False(t, alive, "closing a session must release the state the owner watches")
}

func TestOwnerCancelsAnOrphanedRequest(t *testing.T) {
	// The owner's reaction to a departed caller: it cancels that one request
	// on the link. Driving pump directly keeps this off the orphan-check
	// interval, which is sizing rather than behaviour.
	f := newForwardedFixture(t)
	f.owner.orphanInterval = 20 * time.Millisecond
	ctx := context.Background()

	requestID := uuid.NewString()
	state := stateStore{kv: f.kv}
	require.NoError(t, state.createPending(ctx, RequestState{
		Phase:            PhasePending,
		RequestID:        requestID,
		OrgID:            testOrg.String(),
		DeviceName:       testDevice,
		ServingReplicaID: testServing,
	}))

	f.owner.start(ctx, &ForwardedRequest{
		RequestID:        requestID,
		OrgID:            testOrg,
		DeviceName:       testDevice,
		LinkID:           f.linkID,
		ServingReplicaID: testServing,
		Request:          mustEncodeLinkRequest(t),
	})
	req := f.peer.awaitRequest(t)
	require.Equal(t, requestID, req.RequestID)

	// The caller goes away.
	require.NoError(t, state.release(ctx, requestID))

	// The agent sees a cancel for exactly this request, and the link stays up.
	deadline := time.After(testTimeout)
	for {
		select {
		case env, ok := <-f.peer.received:
			require.True(t, ok, "the link closed instead of cancelling one request")
			if env.Kind == protocol.KindCancel {
				assert.Equal(t, requestID, env.RequestID, "the cancel must name the orphaned request and no other")
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for the orphaned request to be cancelled")
		}
	}
}

func TestRecordRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		rec  Record
	}{
		{name: "When an acceptance record is encoded it should round trip", rec: Record{Kind: RecordAccepted}},
		{name: "When a refusal record is encoded it should round trip", rec: Record{Kind: RecordRefused, Message: "link moved"}},
		{name: "When a data record is encoded it should round trip", rec: Record{Kind: RecordData, Payload: json.RawMessage(`{"a":1}`)}},
		{name: "When a result record is encoded it should round trip", rec: Record{Kind: RecordResult, Status: NewStatus(protocol.CodeOK, "")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := tt.rec.encode()
			require.NoError(t, err)

			got, err := decodeRecord(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.rec.Kind, got.Kind)
			assert.Equal(t, tt.rec.Terminal(), got.Terminal())
		})
	}

	t.Run("When a record has no kind it should be refused", func(t *testing.T) {
		_, err := decodeRecord([]byte(`{"payload":{}}`))
		assert.Error(t, err)
	})
}

func TestForwardedRequestRoundTrip(t *testing.T) {
	req := ForwardedRequest{
		RequestID:        testRequestID,
		OrgID:            testOrg,
		DeviceName:       testDevice,
		LinkID:           testLinkID,
		ServingReplicaID: testServing,
		Request:          mustEncodeLinkRequest(t),
	}

	raw, err := req.encode()
	require.NoError(t, err)

	got, err := decodeForwardedRequest(raw)
	require.NoError(t, err)
	assert.Equal(t, req.RequestID, got.RequestID)
	assert.Equal(t, req.OrgID, got.OrgID)
	assert.Equal(t, req.LinkID, got.LinkID)
	assert.JSONEq(t, string(req.Request), string(got.Request))

	// The request must read back as the same message the link would send,
	// not merely as the same bytes.
	linkReq, err := got.LinkRequest()
	require.NoError(t, err)
	assert.NotNil(t, linkReq.GetLog().GetJournal())

	t.Run("When a forwarded request is missing its linkId it should be refused", func(t *testing.T) {
		_, err := decodeForwardedRequest([]byte(`{"requestId":"r","deviceName":"d"}`))
		assert.Error(t, err)
	})
}

// mustEncodeLinkRequest renders the one dispatched arm for a forwarded
// request literal.
func mustEncodeLinkRequest(t *testing.T) json.RawMessage {
	t.Helper()
	raw, err := EncodeLinkRequest(logRequest())
	require.NoError(t, err)
	return raw
}
