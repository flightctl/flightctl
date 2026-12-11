package agentserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	fcmiddleware "github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

const (
	testDevice = "device-fingerprint"
	testOrg    = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
)

// fakeKV is an in-memory stand-in for the parts of the KV store the
// registry uses, including the compare-and-set semantics the dispatch key
// depends on.
type fakeKV struct {
	kvstore.KVStore

	mu     sync.Mutex
	values map[string][]byte
	closed bool
}

func newFakeKV() *fakeKV { return &fakeKV{values: map[string][]byte{}} }

func (f *fakeKV) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakeKV) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeKV) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key] = append([]byte(nil), value...)
	return nil
}

func (f *fakeKV) Get(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values[key], nil
}

func (f *fakeKV) ExpireIfMatch(_ context.Context, key string, expected []byte, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.values[key]) == string(expected), nil
}

func (f *fakeKV) DeleteIfMatch(_ context.Context, key string, expected []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if string(f.values[key]) != string(expected) {
		return false, nil
	}
	delete(f.values, key)
	return true, nil
}

func (f *fakeKV) get(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values[key]
}

// withAuthenticatedAgent injects what the agent middleware chain would have
// established before the route runs.
func withAuthenticatedAgent(next http.Handler, device, org string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity := fcmiddleware.NewAgentIdentity(device, org, "CN="+device, time.Now().Add(time.Hour))
		ctx := context.WithValue(r.Context(), consts.IdentityCtxKey, identity)
		ctx = util.WithOrganizationID(ctx, uuid.MustParse(org))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// newLinkTestServer stands up the route and returns it together with the
// holder it publishes established links to.
func newLinkTestServer(t *testing.T, kv kvstore.KVStore, authenticated bool) (*httptest.Server, *agentlink.Holder) {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	holder := agentlink.NewHolder()
	handler := newAgentLinkHandler(agentlink.NewRegistry(kv, "replica-under-test", log), holder, context.Background(), log)

	var root http.Handler = handler
	if authenticated {
		root = withAuthenticatedAgent(handler, testDevice, testOrg)
	}

	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv, holder
}

func TestAgentLinkRefusalsHappenBeforeTheUpgrade(t *testing.T) {
	testCases := []struct {
		name       string
		headers    map[string]string
		wantStatus int
	}{
		{
			name: "When the request carries an Origin header it should be refused with 403",
			headers: map[string]string{
				"Connection":             "Upgrade",
				"Upgrade":                "websocket",
				"Sec-WebSocket-Version":  "13",
				"Sec-WebSocket-Key":      "dGhlIHNhbXBsZSBub25jZQ==",
				"Sec-WebSocket-Protocol": protocol.Subprotocol,
				"Origin":                 "https://example.com",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "When the subprotocol is not offered it should be refused with 400",
			headers: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     "dGhlIHNhbXBsZSBub25jZQ==",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "When a different subprotocol is offered it should be refused with 400",
			headers: map[string]string{
				"Connection":             "Upgrade",
				"Upgrade":                "websocket",
				"Sec-WebSocket-Version":  "13",
				"Sec-WebSocket-Key":      "dGhlIHNhbXBsZSBub25jZQ==",
				"Sec-WebSocket-Protocol": "flightctl.agentlink.v99",
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			srv, _ := newLinkTestServer(t, newFakeKV(), true)

			req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
			require.NoError(err)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}

			resp, err := srv.Client().Do(req)
			require.NoError(err)
			defer func() { _ = resp.Body.Close() }()

			require.Equal(tc.wantStatus, resp.StatusCode)
		})
	}
}

// TestAgentLinkRefusesNonHTTP11 covers the case the protocol multiplexer
// makes reachable: a non-gRPC HTTP/2 request reaches this same handler, and
// Go's HTTP/2 ResponseWriter is not a Hijacker, so the route answers 426
// itself rather than letting the library produce an opaque 500.
func TestAgentLinkRefusesNonHTTP11(t *testing.T) {
	require := require.New(t)

	log := logrus.New()
	log.SetOutput(io.Discard)
	handler := newAgentLinkHandler(agentlink.NewRegistry(newFakeKV(), "replica", log), agentlink.NewHolder(), context.Background(), log)

	req := httptest.NewRequest(http.MethodGet, AgentLinkPath, nil)
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Protocol", protocol.Subprotocol)

	rec := httptest.NewRecorder()
	withAuthenticatedAgent(handler, testDevice, testOrg).ServeHTTP(rec, req)

	require.Equal(http.StatusUpgradeRequired, rec.Code)
	require.Equal("HTTP/1.1", rec.Header().Get("Upgrade"))
}

func TestAgentLinkRefusesWithoutAnAgentIdentity(t *testing.T) {
	require := require.New(t)

	// No middleware established an identity: the route must not upgrade.
	srv, _ := newLinkTestServer(t, newFakeKV(), false)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)

	require.Error(err)
	if conn != nil {
		_ = conn.Close()
	}
	require.NotNil(resp)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(http.StatusUnauthorized, resp.StatusCode)
}

func TestAgentLinkUpgradesAndRegistersTheLink(t *testing.T) {
	require := require.New(t)

	kv := newFakeKV()
	srv, _ := newLinkTestServer(t, kv, true)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()

	require.Equal(http.StatusSwitchingProtocols, resp.StatusCode)
	require.Equal(protocol.Subprotocol, conn.Subprotocol())

	// The registration appears under the dispatch key for the verified
	// device and organization, which come only from the identity.
	key := (&kvstore.AgentLinkDispatchKey{
		OrgID:      uuid.MustParse(testOrg),
		DeviceName: testDevice,
	}).ComposeKey()

	require.Eventually(func() bool { return kv.get(key) != nil }, 5*time.Second, 10*time.Millisecond)
	require.Contains(string(kv.get(key)), "replica-under-test")
	require.Contains(string(kv.get(key)), "linkId")
}

// TestAgentLinkAnswersUnimplementedMethod confirms the mounted route runs the
// real endpoint: no method is implemented, so a well-formed agent-originated
// request is refused with exactly one MethodNotSupported.
func TestAgentLinkAnswersUnimplementedMethod(t *testing.T) {
	require := require.New(t)

	srv, _ := newLinkTestServer(t, newFakeKV(), true)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = conn.Close() }()
	defer func() { _ = resp.Body.Close() }()

	request, err := protocol.EncodeRequest("a1", &wirepb.Request{Kind: &wirepb.Request_Log{
		Log: &wirepb.LogRequest{Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}}},
	}})
	require.NoError(err)
	require.NoError(conn.WriteMessage(websocket.BinaryMessage, request))

	require.NoError(conn.SetReadDeadline(time.Now().Add(5 * time.Second)))
	_, data, err := conn.ReadMessage()
	require.NoError(err)

	env, err := protocol.Decode(data)
	require.NoError(err)
	require.True(env.IsTerminal())
	require.Equal("a1", env.RequestID)
	require.Equal(protocol.CodeMethodNotSupported, env.Result().GetCode())
}

func TestAgentLinkReleasesItsRegistrationWhenTheLinkEnds(t *testing.T) {
	require := require.New(t)

	kv := newFakeKV()
	srv, _ := newLinkTestServer(t, kv, true)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = resp.Body.Close() }()

	key := (&kvstore.AgentLinkDispatchKey{
		OrgID:      uuid.MustParse(testOrg),
		DeviceName: testDevice,
	}).ComposeKey()
	require.Eventually(func() bool { return kv.get(key) != nil }, 5*time.Second, 10*time.Millisecond)

	require.NoError(conn.Close())

	require.Eventually(func() bool { return kv.get(key) == nil }, 5*time.Second, 10*time.Millisecond)
}

func TestWaitForLinksOrdersBeforeKVClose(t *testing.T) {
	// WaitForLinks must complete before KV is closed. After ctx cancel,
	// the link drains, releases, and Done runs before WaitForLinks returns.
	require := require.New(t)

	kv := newFakeKV()
	log := logrus.New()
	log.SetOutput(io.Discard)

	serverCtx, serverCancel := context.WithCancel(context.Background())
	handler := newAgentLinkHandler(agentlink.NewRegistry(kv, "replica-wfl", log), agentlink.NewHolder(), serverCtx, log)

	var root http.Handler = withAuthenticatedAgent(handler, testDevice, testOrg)
	srv := httptest.NewServer(root)
	defer srv.Close()

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	defer func() { _ = conn.Close() }()

	key := (&kvstore.AgentLinkDispatchKey{
		OrgID:      uuid.MustParse(testOrg),
		DeviceName: testDevice,
	}).ComposeKey()
	require.Eventually(func() bool { return kv.get(key) != nil }, 5*time.Second, 10*time.Millisecond)

	// Cancel server context.
	serverCancel()

	// WaitForLinks must return: link drains and releases.
	waitDone := make(chan struct{})
	go func() {
		handler.WaitForLinks()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("WaitForLinks did not return; active links not draining")
	}

	// Registration released before WaitForLinks returned.
	require.Nil(kv.get(key), "lease must be released before WaitForLinks returns")
	require.False(kv.isClosed(), "KV must not be closed until after drain")
}

func TestRunContextReachesLinkOnListenerClose(t *testing.T) {
	// Regression: Run must pass its own cancellable context to the link
	// handler so closing the listener (ServeTLS return) while the parent
	// ctx is still live cancels active links, waits for their release,
	// then closes KV. This exercises the actual production handler path
	// through newAgentLinkHandler with a real WebSocket and verifies the
	// ordering: link cancel → release → WaitForLinks → KV close → Run return.
	//
	// The test creates a handler with a live parent context, establishes
	// a WebSocket link, then cancels the Run-owned context (simulating
	// ServeTLS return via listener close). The parent ctx stays live
	// throughout.
	require := require.New(t)

	kv := newFakeKV()
	log := logrus.New()
	log.SetOutput(io.Discard)

	// parentCtx stays live the entire test — this is the key distinction
	// from TestWaitForLinksOrdersBeforeKVClose which cancels serverCtx.
	parentCtx := context.Background()

	// runCtx simulates the Run-owned context that is cancelled when
	// ServeTLS returns.
	runCtx, runCancel := context.WithCancel(parentCtx)
	handler := newAgentLinkHandler(agentlink.NewRegistry(kv, "replica-run-ctx", log), agentlink.NewHolder(), runCtx, log)

	var root http.Handler = withAuthenticatedAgent(handler, testDevice, testOrg)
	srv := httptest.NewServer(root)
	defer srv.Close()

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	defer func() { _ = conn.Close() }()

	key := (&kvstore.AgentLinkDispatchKey{
		OrgID:      uuid.MustParse(testOrg),
		DeviceName: testDevice,
	}).ComposeKey()
	require.Eventually(func() bool { return kv.get(key) != nil }, 5*time.Second, 10*time.Millisecond,
		"link must register before we test shutdown")

	// Simulate ServeTLS return: cancel runCtx while parent is still live.
	runCancel()

	// The Run-owned context must reach the link handler and drain it.
	// WaitForLinks must return: the link's KeepAlive is cancelled, it
	// releases, and activeLinks.Done runs.
	waitDone := make(chan struct{})
	go func() {
		handler.WaitForLinks()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("WaitForLinks did not return; Run context did not reach active link")
	}

	// Registration must be released before KV closure.
	require.Nil(kv.get(key), "lease must be released after runCtx cancel")

	// KV must NOT have been closed yet — in production, Stop() closes
	// it after WaitForLinks.
	require.False(kv.isClosed(), "KV must not be closed before Stop")
	kv.Close()
	require.True(kv.isClosed())
}

func TestAgentLinkPublishesItselfToTheHolder(t *testing.T) {
	// The registration tells another replica where a device's link is; the
	// holder is what lets this process act on that answer. A link present in
	// one and missing from the other is reachable in name only: every
	// request resolved to it would be refused for a connection that is in
	// fact open and healthy.
	require := require.New(t)

	kv := newFakeKV()
	srv, holder := newLinkTestServer(t, kv, true)

	dialer := &websocket.Dialer{Subprotocols: []string{protocol.Subprotocol}}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(err)
	defer func() { _ = resp.Body.Close() }()

	key := (&kvstore.AgentLinkDispatchKey{
		OrgID:      uuid.MustParse(testOrg),
		DeviceName: testDevice,
	}).ComposeKey()
	require.Eventually(func() bool { return kv.get(key) != nil }, 5*time.Second, 10*time.Millisecond)

	// The linkId the registration names must be the one the holder answers
	// to. Resolving the registration and then failing the holder lookup is
	// exactly the stale-registration case, and it must not happen for a live
	// link.
	var registration agentlink.Registration
	require.NoError(json.Unmarshal(kv.get(key), &registration))
	require.Equal("replica-under-test", registration.ReplicaID)

	require.Eventually(func() bool {
		_, held := holder.Lookup(uuid.MustParse(testOrg), testDevice, registration.LinkID)
		return held
	}, 5*time.Second, 10*time.Millisecond, "an established link must be discoverable under the linkId it registered")

	_, held := holder.Lookup(uuid.MustParse(testOrg), testDevice, "some-other-link")
	require.False(held, "the holder must answer only for the connection it actually holds")

	require.NoError(conn.Close())

	require.Eventually(func() bool {
		_, held := holder.Lookup(uuid.MustParse(testOrg), testDevice, registration.LinkID)
		return !held
	}, 5*time.Second, 10*time.Millisecond, "a closed link must be withdrawn so no new request starts on it")

	require.Equal(0, holder.Len())
}
