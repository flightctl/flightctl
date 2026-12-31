package logsession_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/agent/client"
	agentlogsession "github.com/flightctl/flightctl/internal/agent/device/logsession"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/api_server/agentserver"
	cacfg "github.com/flightctl/flightctl/internal/config/ca"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/logsession"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	devicelogsservice "github.com/flightctl/flightctl/internal/service/devicelogs"
	transportv1beta1 "github.com/flightctl/flightctl/internal/transport/v1beta1"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const roundTripFingerprint = "abcdef0123456789abcdef0123456789"

// This file drives the whole path with local fixtures: an authorized REST
// request opens a session, the session identifier reaches the device through
// the rendered spec, the device claims it over the agent API, and the device's
// log content comes back as the newline-delimited JSON body.

// ---------------------------------------------------------------- fixtures

// scriptedJournal answers journalctl from a fixed stdout.
type scriptedJournal struct {
	executer.Executer
	stdout string
	stderr string
	exit   int
}

func (e *scriptedJournal) ExecuteWithContext(context.Context, string, ...string) (string, string, int) {
	return e.stdout, e.stderr, e.exit
}

func (e *scriptedJournal) ExecuteWithBoundedOutputFromDir(context.Context, string, string, []string, int, ...string) (string, string, int) {
	return e.stdout, e.stderr, e.exit
}

// duplex carries the two directions of one Serve call in memory, so the two
// real handlers meet without a socket.
type duplex struct {
	toServer  chan *pb.DeviceLogsMessage
	toClient  chan *pb.DeviceLogsQuery
	closeOnce sync.Once
	ctx       context.Context
}

type serverSide struct {
	grpc.ServerStream
	d *duplex
}

func (s *serverSide) Context() context.Context { return s.d.ctx }

func (s *serverSide) Send(query *pb.DeviceLogsQuery) error {
	select {
	case s.d.toClient <- query:
		return nil
	case <-s.d.ctx.Done():
		return s.d.ctx.Err()
	}
}

func (s *serverSide) Recv() (*pb.DeviceLogsMessage, error) {
	select {
	case message, ok := <-s.d.toServer:
		if !ok {
			return nil, io.EOF
		}
		return message, nil
	case <-s.d.ctx.Done():
		return nil, s.d.ctx.Err()
	}
}

type clientSide struct {
	grpc.ClientStream
	d *duplex
}

func (c *clientSide) Context() context.Context { return c.d.ctx }

func (c *clientSide) Send(message *pb.DeviceLogsMessage) error {
	select {
	case c.d.toServer <- message:
		return nil
	case <-c.d.ctx.Done():
		return c.d.ctx.Err()
	}
}

func (c *clientSide) Recv() (*pb.DeviceLogsQuery, error) {
	select {
	case query, ok := <-c.d.toClient:
		if !ok {
			return nil, io.EOF
		}
		return query, nil
	case <-c.d.ctx.Done():
		return nil, c.d.ctx.Err()
	}
}

func (c *clientSide) CloseSend() error {
	c.d.closeOnce.Do(func() { close(c.d.toServer) })
	return nil
}

// inProcessClient is the agent's view of the agent API: every Serve call runs
// the production server handler against an authenticated peer.
type inProcessClient struct {
	server   *agentserver.DeviceLogsHandler
	peerCtx  context.Context
	mu       sync.Mutex
	finished []chan error
}

func (c *inProcessClient) Serve(ctx context.Context, _ ...grpc.CallOption) (pb.DeviceLogsService_ServeClient, error) {
	streamCtx, cancel := context.WithCancel(c.peerCtx)
	go func() {
		<-ctx.Done()
		cancel()
	}()

	d := &duplex{
		toServer: make(chan *pb.DeviceLogsMessage, 16),
		toClient: make(chan *pb.DeviceLogsQuery, 1),
		ctx:      streamCtx,
	}
	done := make(chan error, 1)
	c.mu.Lock()
	c.finished = append(c.finished, done)
	c.mu.Unlock()

	go func() {
		defer cancel()
		done <- c.server.Serve(&serverSide{d: d})
	}()
	return &clientSide{d: d}, nil
}

// staticWatcher yields one rendered spec and then reports the end of the
// stream once the context is done. Waiting on the context rather than on the
// goroutine that runs the manager is what lets Run return: that goroutine
// cannot finish while this call is still blocked inside it.
type staticWatcher struct {
	ctx context.Context
	// ready is closed once spec has been settled, which is also what
	// publishes the write to whoever reads it here.
	ready chan struct{}
	once  sync.Once
	spec  *v1beta1.Device
}

func (w *staticWatcher) Pop() (*v1beta1.Device, error) {
	select {
	case <-w.ready:
	case <-w.ctx.Done():
		return nil, io.EOF
	}
	var device *v1beta1.Device
	w.once.Do(func() { device = w.spec })
	if device != nil {
		return device, nil
	}
	<-w.ctx.Done()
	return nil, io.EOF
}

func (w *staticWatcher) TryPop() (*v1beta1.Device, bool, error) { return nil, false, nil }

// recordingNotifier stands in for the rendered-version bus.
type recordingNotifier struct {
	mu       sync.Mutex
	notified int
}

func (n *recordingNotifier) NotifyDeviceLogs(context.Context, uuid.UUID, string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notified++
	return nil
}

func (n *recordingNotifier) ClearDeviceLogsNotification(context.Context, uuid.UUID, string) error {
	return nil
}

func (n *recordingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.notified
}

func devicePeerContext(t *testing.T) (context.Context, *cacfg.Config) {
	t.Helper()
	caConfig := cacfg.NewDefault(t.TempDir())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: caConfig.DeviceCommonNamePrefix + roundTripFingerprint},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{cert},
			VerifiedChains:   [][]*x509.Certificate{{cert}},
		}},
	}), caConfig
}

// newLogRouter mounts the real transport over the real generated route, so
// the query binding and the JSONL framing under test are the shipped ones.
func newLogRouter(service devicelogsservice.Service) http.Handler {
	handler := transportv1beta1.NewTransportHandler(
		nil, nil, nil, service, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		convertv1beta1.NewConverter(), nil, nil, nil, nil,
	)
	wrapper := server.ServerInterfaceWrapper{
		Handler: handler,
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		},
	}
	router := chi.NewRouter()
	router.Get("/api/v1/devices/{name}/logs", wrapper.GetDeviceLogs)
	return router
}

func journalRequest() *pb.DeviceLogRequest {
	return &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}}}
}

// harness is the whole stack wired together.
type harness struct {
	t         *testing.T
	registry  *logsession.Registry
	devices   *deviceservice.MockService
	notifier  *recordingNotifier
	transport http.Handler
	server    *agentserver.DeviceLogsHandler
	peerCtx   context.Context

	mu          sync.Mutex
	annotations map[string]string
}

func newHarness(t *testing.T, deviceName string, device *domain.Device) *harness {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	peerCtx, caConfig := devicePeerContext(t)
	registry := logsession.NewRegistry()
	h := &harness{
		t:           t,
		registry:    registry,
		devices:     deviceservice.NewMockService(ctrl),
		notifier:    &recordingNotifier{},
		peerCtx:     peerCtx,
		annotations: map[string]string{},
		server:      agentserver.NewDeviceLogsHandler(logrus.New(), crypto.NewCAClient(caConfig, nil), registry),
	}

	h.devices.EXPECT().GetDevice(gomock.Any(), gomock.Any(), deviceName).
		DoAndReturn(func(context.Context, uuid.UUID, string) (*domain.Device, domain.Status) {
			h.mu.Lock()
			defer h.mu.Unlock()
			copied := *device
			annotations := map[string]string{}
			for k, v := range h.annotations {
				annotations[k] = v
			}
			copied.Metadata.Annotations = &annotations
			return &copied, domain.StatusOK()
		}).AnyTimes()

	h.devices.EXPECT().UpdateDeviceAnnotations(gomock.Any(), gomock.Any(), deviceName, gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, add map[string]string, remove []string, options ...deviceservice.AnnotationUpdateOptions) domain.Status {
			h.mu.Lock()
			defer h.mu.Unlock()
			copied := *device
			current := map[string]string{}
			for k, v := range h.annotations {
				current[k] = v
			}
			copied.Metadata.Annotations = &current
			for _, option := range options {
				if option.Merge == nil {
					continue
				}
				var err error
				if add, remove, err = option.Merge(&copied); err != nil {
					return domain.StatusInternalServerError(err.Error())
				}
			}
			updated := map[string]string{}
			for k, v := range h.annotations {
				updated[k] = v
			}
			for k, v := range add {
				updated[k] = v
			}
			for _, k := range remove {
				delete(updated, k)
			}
			h.annotations = updated
			return domain.StatusOK()
		}).AnyTimes()

	sessions, err := logsession.NewManager(h.devices, registry, h.notifier, logrus.New())
	require.NoError(t, err)
	service, err := devicelogsservice.NewServiceHandler(h.devices, sessions, 1000, logrus.New())
	require.NoError(t, err)
	h.transport = newLogRouter(service)
	return h
}

// logSessions reads the identifiers currently published to the device.
func (h *harness) logSessions() []v1beta1.DeviceLogSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw := h.annotations[domain.DeviceAnnotationLogs]
	if raw == "" {
		return nil
	}
	var sessions []v1beta1.DeviceLogSession
	require.NoError(h.t, json.Unmarshal([]byte(raw), &sessions))
	return sessions
}

// startAgent runs the device's log session manager over the rendered spec it
// would have received.
func (h *harness) startAgent(ctx context.Context, journalOutput string) *inProcessClient {
	h.t.Helper()
	logger := log.NewPrefixLogger("agent")
	logsClient := &inProcessClient{server: h.server, peerCtx: h.peerCtx}

	watcher := &staticWatcher{ctx: ctx, ready: make(chan struct{})}
	// Wait for the identifier to reach the rendered spec, then deliver it.
	// This runs on its own goroutine so the manager below can be started
	// straight away and can be joined on its own.
	go func() {
		defer close(watcher.ready)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if sessions := h.logSessions(); len(sessions) > 0 {
				watcher.spec = &v1beta1.Device{Spec: &v1beta1.DeviceSpec{LogSessions: &sessions}}
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()

	manager := agentlogsession.NewManager(
		logsClient,
		watcher,
		agentlogsession.NewJournalSource(logger, client.NewJournalctl(&scriptedJournal{stdout: journalOutput}, v1beta1.RootUsername)),
		agentlogsession.NewFileSource(logger),
		logger,
	)
	running := make(chan struct{})
	go func() {
		defer close(running)
		manager.Run(ctx)
	}()

	// The context is done by the time cleanups run, so the poll, the manager
	// and every handler it opened have all been told to stop. Teardown joins
	// them in that order against one budget for the whole wait, so a slow
	// join cannot hand the next one a fresh budget of its own, and no
	// goroutine is left running past the test that started it. The budget is
	// a context rather than a timer channel: a channel from time.After
	// carries a single value, so the first wait to time out would take it and
	// leave every later wait with nothing to observe. A cancelled context
	// stays cancelled, so every wait sees the same expiry, and the first one
	// that does ends the teardown rather than starting another wait.
	h.t.Cleanup(func() {
		budget, cancelBudget := context.WithTimeout(context.Background(), agentTeardownBudget)
		defer cancelBudget()

		if !joined(budget, watcher.ready) {
			h.t.Error("the spec poll did not return within the teardown budget after the context ended")
			return
		}
		if !joined(budget, running) {
			h.t.Error("the agent log session manager did not return within the teardown budget after the context ended")
			// Run returns only once the sessions it is serving have finished,
			// so a manager still running may yet open a stream. Its set of
			// handlers is not a complete snapshot to judge, and waiting on it
			// would be waiting past a budget that has already expired.
			return
		}
		logsClient.requireStreamsEnded(h.t, budget)
	})
	return logsClient
}

// agentTeardownBudget bounds the whole teardown wait, not each join inside it.
const agentTeardownBudget = 30 * time.Second

// joined waits for one already-cancelled goroutine to finish, under the single
// budget the whole teardown shares, and reports whether it finished. The
// budget is observed through a context, so an expiry one caller sees is an
// expiry every later caller sees too.
func joined(budget context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-budget.Done():
		return false
	}
}

func TestTeardownWaitsAllObserveTheSameExpiry(t *testing.T) {
	require := require.New(t)

	// A budget that has already expired is exactly the state every wait after
	// the first timeout has to observe.
	expired, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()

	// A goroutine that never finishes: each wait can only end on the budget.
	unfinished := make(chan struct{})
	for i := range 3 {
		require.False(joined(expired, unfinished),
			"wait %d must see the expired budget rather than block on it", i)
	}

	// While the budget is live a goroutine that has finished is still joined.
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	finished := make(chan struct{})
	close(finished)
	require.True(joined(live, finished))

	// Why a context and not a timer channel: a timer delivers one value, and
	// the first wait to time out takes it. Anything waiting afterwards would
	// have nothing left to observe and would block for good.
	single := time.After(time.Nanosecond)
	<-single
	select {
	case <-single:
		require.Fail("a timer channel cannot signal a second wait")
	default:
	}
}

// requireStreamsEnded joins every handler this client started and looks at how
// each one ended. A handler ends cleanly, or with the cancellation the ending
// test itself caused; anything else is a real result the fixture used to
// discard. At least one handler is expected, because every test here opens a
// stream.
func (c *inProcessClient) requireStreamsEnded(t *testing.T, budget context.Context) {
	t.Helper()
	c.mu.Lock()
	finished := append([]chan error(nil), c.finished...)
	c.mu.Unlock()
	require.NotEmpty(t, finished, "the round trip always opens at least one log stream")
	for _, done := range finished {
		select {
		case err := <-done:
			if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) ||
				status.Code(err) == codes.Canceled {
				continue
			}
			t.Errorf("a device log handler ended with %v", err)
		case <-budget.Done():
			// The budget covers the whole teardown, so there is nothing left
			// to wait with for the handlers after this one.
			t.Error("a device log handler did not return within the teardown budget")
			return
		}
	}
}

// startSession opens a session the way the REST boundary does.
func (h *harness) startSession(t *testing.T) (*logsession.Session, domain.Status) {
	t.Helper()
	sessions, err := logsession.NewManager(h.devices, h.registry, h.notifier, logrus.New())
	require.NoError(t, err)
	return sessions.StartSession(t.Context(), uuid.Nil, roundTripFingerprint, journalRequest())
}

func (h *harness) get(t *testing.T, query string) *http.Response {
	t.Helper()
	server := httptest.NewServer(h.transport)
	t.Cleanup(server.Close)

	resp, err := server.Client().Get(server.URL + "/api/v1/devices/" + roundTripFingerprint + "/logs?" + query)
	require.NoError(t, err)
	// Every body here is read to completion before the test ends, so closing
	// it is expected to succeed; no close error is tolerated in advance.
	t.Cleanup(func() { require.NoError(t, resp.Body.Close()) })
	return resp
}

func readRecords(t *testing.T, body io.Reader) []v1beta1.DeviceLogRecord {
	t.Helper()
	var records []v1beta1.DeviceLogRecord
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		var record v1beta1.DeviceLogRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.NoError(t, scanner.Err())
	return records
}

func supportedDevice() *domain.Device {
	return &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr(roundTripFingerprint)},
		Spec:     &domain.DeviceSpec{},
		Status: &domain.DeviceStatus{
			SystemInfo: domain.DeviceSystemInfo{
				AgentVersion:        "v1.5.0",
				DeviceLogsSupported: lo.ToPtr(true),
			},
		},
	}
}

// ---------------------------------------------------------------- the path

func TestDeviceLogsTravelFromTheDeviceToTheCaller(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.startAgent(ctx, "one\ntwo\nthree\n")

	resp := h.get(t, "source=journal")
	require.Equal(http.StatusOK, resp.StatusCode)
	require.Equal("application/jsonl", resp.Header.Get("Content-Type"))

	records := readRecords(t, resp.Body)
	require.NotEmpty(records)

	var content strings.Builder
	for _, record := range records {
		require.Nil(record.Status, "a successful response carries no terminal record")
		content.WriteString(lo.FromPtr(record.Content))
	}
	require.Equal("one\ntwo\nthree\n", content.String())

	require.GreaterOrEqual(h.notifier.count(), 1, "the device should have been woken")
	require.Empty(h.logSessions(), "the identifier should be withdrawn once the response ends")
	require.Equal(0, h.registry.Len())
}

func TestDeviceLogsReportTheDeviceVerdictInBand(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// A file under the permitted root that does not exist: the device decides.
	h.startAgent(ctx, "")

	resp := h.get(t, "source=file&path=/var/log/flightctl-no-such-log-fixture")
	require.Equal(http.StatusNotFound, resp.StatusCode)

	var status v1beta1.Status
	require.NoError(json.NewDecoder(resp.Body).Decode(&status))
	require.Equal(devicelogs.ReasonSourceNotFound, status.Reason,
		"an absent log source must be distinguishable from an absent device")
}

func TestDeviceLogsRefuseAMalformedRequestBeforeAnyDeviceIsInvolved(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	resp := h.get(t, "source=file&path=/etc/shadow")
	require.Equal(http.StatusBadRequest, resp.StatusCode)

	var status v1beta1.Status
	require.NoError(json.NewDecoder(resp.Body).Decode(&status))
	require.Equal(devicelogs.ReasonSourceNotPermitted, status.Reason)
	require.Equal(0, h.registry.Len(), "a refused request should open no session")
	require.Empty(h.logSessions(), "a refused request should publish no identifier")
	require.Equal(0, h.notifier.count())
}

func TestDeviceLogsRefuseAnAgentThatCannotServeThem(t *testing.T) {
	for _, tc := range []struct {
		name      string
		supported *bool
	}{
		{name: "When the agent explicitly denies support", supported: lo.ToPtr(false)},
		{name: "When the agent omits the capability", supported: nil},
	} {
		t.Run(tc.name+" it should be refused before a session exists", func(t *testing.T) {
			require := require.New(t)
			device := supportedDevice()
			device.Status.SystemInfo.AgentVersion = "v99.0.0"
			device.Status.SystemInfo.DeviceLogsSupported = tc.supported
			h := newHarness(t, roundTripFingerprint, device)

			resp := h.get(t, "source=journal")
			require.Equal(http.StatusNotImplemented, resp.StatusCode)

			var status v1beta1.Status
			require.NoError(json.NewDecoder(resp.Body).Decode(&status))
			require.Equal(devicelogs.ReasonCapabilityUnsupported, status.Reason)
			require.Equal(0, h.registry.Len())
		})
	}
}

func TestAPendingSessionIsVisibleToTheDeviceBeforeAnyoneWaits(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	// No agent is started, so nothing claims the session.
	session, status := h.startSession(t)
	require.Equal(int32(http.StatusOK), status.Code)

	published := h.logSessions()
	require.Len(published, 1)
	require.Equal(session.ID, published[0].SessionID)
	require.True(published[0].ExpiresAt.After(time.Now()),
		"the device is told when the identifier stops being accepted")

	claimed, err := h.registry.Claim(session.ID, uuid.Nil, roundTripFingerprint)
	require.NoError(err, "the device may claim an identifier it can see")
	require.Equal(session.ID, claimed.ID)
}

func TestAStaleIdentifierIsRefusedAndCannotBeReplayed(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	session, status := h.startSession(t)
	require.Equal(int32(http.StatusOK), status.Code)
	id := session.ID

	// The caller goes away, which withdraws the identifier.
	sessions, err := logsession.NewManager(h.devices, h.registry, h.notifier, logrus.New())
	require.NoError(err)
	sessions.CloseSession(session)
	require.Empty(h.logSessions())

	_, err = h.registry.Claim(id, uuid.Nil, roundTripFingerprint)
	require.ErrorIs(err, logsession.ErrSessionNotFound, "a withdrawn identifier must not be honoured")
}

func TestASessionIsNotAnsweredByAnotherDevice(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	session, status := h.startSession(t)
	require.Equal(int32(http.StatusOK), status.Code)

	_, err := h.registry.Claim(session.ID, uuid.Nil, "another-device-fingerprint")
	require.ErrorIs(err, logsession.ErrSessionNotOwned)

	// The rightful device can still claim it.
	claimed, err := h.registry.Claim(session.ID, uuid.Nil, roundTripFingerprint)
	require.NoError(err)
	require.Equal(session.ID, claimed.ID)
}

func TestConcurrentSessionsAreBoundedPerDevice(t *testing.T) {
	require := require.New(t)
	h := newHarness(t, roundTripFingerprint, supportedDevice())

	sessions, err := logsession.NewManager(h.devices, h.registry, h.notifier, logrus.New())
	require.NoError(err)

	var opened []*logsession.Session
	for {
		session, status := sessions.StartSession(t.Context(), uuid.Nil, roundTripFingerprint, journalRequest())
		if status.Code == http.StatusTooManyRequests {
			require.Equal(devicelogs.ReasonDeviceBusy, status.Reason)
			break
		}
		require.Equal(int32(http.StatusOK), status.Code)
		opened = append(opened, session)
		require.Less(len(opened), 10, "the per-device bound should have been reached")
	}
	require.NotEmpty(opened)
	require.Len(h.logSessions(), len(opened), "every live session should be published exactly once")

	// Closing one must leave the others published.
	sessions.CloseSession(opened[0])
	require.Len(h.logSessions(), len(opened)-1)
}

func TestDeviceLogsReportADeviceKnownUnableToServeThemAsUnavailable(t *testing.T) {
	testCases := []struct {
		name   string
		device func() *domain.Device
	}{
		{
			name: "When the device is decommissioned",
			device: func() *domain.Device {
				d := supportedDevice()
				d.Spec.Decommissioning = &domain.DeviceDecommission{}
				return d
			},
		},
		{
			name: "When the device is awaiting reconnection",
			device: func() *domain.Device {
				d := supportedDevice()
				d.Metadata.Annotations = &map[string]string{domain.DeviceAnnotationAwaitingReconnect: "true"}
				return d
			},
		},
		{
			name: "When the device is paused by conflicts",
			device: func() *domain.Device {
				d := supportedDevice()
				d.Metadata.Annotations = &map[string]string{domain.DeviceAnnotationConflictPaused: "true"}
				return d
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name+" it should be reported as unavailable", func(t *testing.T) {
			require := require.New(t)
			device := tc.device()
			h := newHarness(t, roundTripFingerprint, device)
			if device.Metadata.Annotations != nil {
				h.annotations = *device.Metadata.Annotations
			}

			resp := h.get(t, "source=journal")
			require.Equal(http.StatusServiceUnavailable, resp.StatusCode,
				"a device the control plane knows cannot answer is unavailable, not a status of its own")

			var status v1beta1.Status
			require.NoError(json.NewDecoder(resp.Body).Decode(&status))
			require.Equal(devicelogs.ReasonDeviceUnreachable, status.Reason)

			require.Equal(0, h.registry.Len(), "no session should be opened")
			require.Empty(h.logSessions(), "an ineligible device must not be triggered")
			require.Equal(0, h.notifier.count())
		})
	}
}
