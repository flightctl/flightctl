package logsession

import (
	"context"
	stderrors "errors"
	"sync"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/log"
	"google.golang.org/grpc/status"
)

// knownSessionTTL is how long a finished session identifier is remembered, so
// a session still present in the rendered spec is not answered twice while the
// annotation is being removed.
const knownSessionTTL = 10 * time.Minute

// defaultCloseGrace is how long a finished session lets the service complete
// the call after the half-close before resetting it. It bounds teardown only:
// it starts once the answer is already sent, so it is not a limit on how long
// a session may run.
const defaultCloseGrace = 5 * time.Second

// defaultSetupBudget is how long a session has to open its stream, claim its
// identifier and receive its query.
//
// The transport's keepalive answers a connection that stops responding, not a
// live one that never replies, so these steps need a bound of their own. This
// one sits past that keepalive detection, so a connection fault still gets to
// surface with its own error first, and well inside the window in which the
// service accepts an identifier at all, so a setup that is never going to
// finish is released long before the identifier would lapse. It covers setup
// only and is disarmed when the query arrives.
const defaultSetupBudget = 60 * time.Second

// minSetupBudget floors a budget narrowed by an identifier that is close to
// expiring, so the claim still has time to hear the service's own answer
// rather than being cut short by this device's reading of the clock.
const minSetupBudget = 10 * time.Second

// Manager answers the log sessions published in the device's rendered spec.
type Manager struct {
	client  pb.DeviceLogsServiceClient
	watcher spec.Watcher
	journal *logs.Journal
	file    *logs.File
	log     *log.PrefixLogger

	// retrievals admits a bounded number of concurrent sources. It is created
	// once per manager, so the device's allowance is bounded over the agent's
	// life rather than reset by a reconnect.
	retrievals chan struct{}

	// closeGrace bounds the teardown of a finished session; see
	// defaultCloseGrace.
	closeGrace time.Duration

	// setupBudget bounds the steps before a session's query arrives; see
	// defaultSetupBudget.
	setupBudget time.Duration

	mu     sync.Mutex
	known  map[string]time.Time
	active sync.WaitGroup
}

// NewManager returns a manager for the device's log sessions.
func NewManager(
	client pb.DeviceLogsServiceClient,
	watcher spec.Watcher,
	journal *logs.Journal,
	file *logs.File,
	logger *log.PrefixLogger,
) *Manager {
	return &Manager{
		client:      client,
		watcher:     watcher,
		journal:     journal,
		file:        file,
		log:         logger,
		retrievals:  make(chan struct{}, MaxConcurrentRetrievals),
		closeGrace:  defaultCloseGrace,
		setupBudget: defaultSetupBudget,
		known:       make(map[string]time.Time),
	}
}

// Run answers sessions until the spec watcher stops.
func (m *Manager) Run(ctx context.Context) {
	m.log.Info("Starting device log session manager")
	defer m.log.Info("Device log session manager stopped")

	for {
		desired, err := m.watcher.Pop()
		if err != nil {
			m.active.Wait()
			return
		}
		m.sync(ctx, desired.Spec)
	}
}

func (m *Manager) sync(ctx context.Context, desired *v1beta1.DeviceSpec) {
	if desired == nil {
		return
	}
	for _, session := range desired.GetLogSessions() {
		if !m.claim(session) {
			continue
		}
		m.active.Add(1)
		go func(session v1beta1.DeviceLogSession) {
			defer m.active.Done()
			m.serve(ctx, session)
		}(session)
	}
}

// claim records a session as being handled and reports whether this manager
// should answer it. A session already seen, or one whose identifier has
// expired, is skipped.
func (m *Manager) claim(session v1beta1.DeviceLogSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	for id, seen := range m.known {
		if now.Sub(seen) > knownSessionTTL {
			delete(m.known, id)
		}
	}
	if session.SessionID == "" {
		return false
	}
	if _, seen := m.known[session.SessionID]; seen {
		return false
	}
	if !session.ExpiresAt.IsZero() && !now.Before(session.ExpiresAt) {
		// An identifier the service will no longer accept is not worth a
		// connection. The identifier is sensitive, so it stays out of the
		// log.
		m.log.Debug("Skipping a log session whose identifier has expired")
		m.known[session.SessionID] = now
		return false
	}
	m.known[session.SessionID] = now
	return true
}

// serve answers one session end to end.
//
// Neither the session identifier nor the peer's own error text is logged here.
// The identifier is sensitive, and the text is free-form and may quote it
// back, so these events carry the stage they failed at and the bounded status
// code the peer classified them with.
func (m *Manager) serve(ctx context.Context, session v1beta1.DeviceLogSession) {
	// The stream gets its own cancellation so the session can release it on
	// every exit. It is cancelled only once the session is over, and on the
	// ordinary path only after the service has finished the call, so a result
	// already handed to the transport is flushed rather than reset.
	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()

	// Opening the stream, claiming the identifier and receiving the query have
	// no bound of their own. The transport's keepalive reports a connection
	// that stops responding, not a live one that never replies, so a service
	// that accepts the connection and then says nothing would hold this
	// session for the agent's life. The bound covers exactly those three steps
	// and is disarmed the moment the query arrives.
	setup := newSetupBound(m.setupBudgetFor(session), cancelCall)
	defer func() {
		// Releases the bound on every exit, and reports a budget that ran out
		// exactly once, from here. The timer itself only decides and cancels,
		// so tearing the call down never waits on the log; and a session the
		// agent's own context ended disarms cleanly and says nothing, which
		// is what separates the two causes.
		if !setup.disarm() {
			m.log.Error("The log session ran out of setup time before its query arrived")
		}
	}()

	stream, err := m.client.Serve(callCtx)
	if err != nil {
		m.log.Errorf("Failed to open the log stream: %s", status.Code(err))
		return
	}

	// received is closed once the receive half has ended. It stays nil until
	// the query has arrived, because until then this goroutine is the
	// receiver.
	var received chan struct{}
	defer func() {
		if err := stream.CloseSend(); err != nil {
			m.log.Debugf("Closing the log stream: %s", status.Code(err))
		}
		if received != nil {
			m.finishCall(ctx, cancelCall, received)
		}
	}()

	if err := stream.Send(&pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Attach{
		Attach: &pb.DeviceLogsAttach{SessionId: session.SessionID},
	}}); err != nil {
		m.log.Errorf("Failed to claim the log session: %s", status.Code(err))
		return
	}

	query, err := stream.Recv()
	if err != nil {
		m.log.Errorf("The log session was not accepted: %s", status.Code(err))
		return
	}

	// Setup is over. Disarming is final, so nothing below can be interrupted
	// by the budget however long the session runs. If the budget got there
	// first the call is already cancelled and there is nothing to answer on;
	// the deferred release reports it.
	if !setup.disarm() {
		return
	}

	// The service ends the call when the caller goes away, and that end is
	// visible only to a receive: a half-close does not report it, and the
	// stream's context is done only when the context this call was made with
	// is done, not when the peer finishes the call. A source that is merely
	// waiting for its next line sends nothing, so with no receive in flight
	// nothing would fail and it would hold its retrieval slot until the agent
	// stops.
	retrieval, endRetrieval := context.WithCancel(callCtx)
	defer endRetrieval()
	received = make(chan struct{})
	go func() {
		defer close(received)
		defer endRetrieval()
		// From here this is the stream's only receiver. Draining until a
		// receive fails is also the only thing that releases the stream's own
		// resources; a half-close does not.
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()

	// Cancelling the retrieval stops the source without resetting the stream,
	// so a result already handed to the transport is not torn down.
	m.answer(retrieval, stream, query.GetRequest())
}

// setupBudgetFor is how long this session has to reach its query. An
// identifier the service will stop accepting sooner than the budget bounds it
// further, because what setup is waiting on is a claim that would be refused;
// a session that names no expiry gets the whole budget. The floor keeps that
// narrowing usable, but it only ever raises a narrowed budget back towards
// the manager's own, never past it: the configured budget is the ceiling.
// Either way the bound ends at the handoff, so an expiry never limits a
// session that is already running.
func (m *Manager) setupBudgetFor(session v1beta1.DeviceLogSession) time.Duration {
	if session.ExpiresAt.IsZero() {
		return m.setupBudget
	}
	remaining := time.Until(session.ExpiresAt)
	if remaining >= m.setupBudget {
		return m.setupBudget
	}
	return max(remaining, min(minSetupBudget, m.setupBudget))
}

// setupBound cancels a session that has not reached its query within its
// budget, and does nothing at all once disarmed.
type setupBound struct {
	timer *time.Timer

	mu       sync.Mutex
	disarmed bool
	expired  bool
}

// newSetupBound arms a bound that cancels the session if the budget passes
// before the handoff. Only the decision is taken under the lock: the cancel
// runs outside it, so ending the call never waits on anything the decision
// does not need.
func newSetupBound(budget time.Duration, cancel context.CancelFunc) *setupBound {
	b := &setupBound{}
	b.timer = time.AfterFunc(budget, func() {
		if b.expire() {
			cancel()
		}
	})
	return b
}

// expire records that the budget ran out and reports whether it got there
// before the handoff did.
func (b *setupBound) expire() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disarmed {
		return false
	}
	b.expired = true
	return true
}

// disarm stops the bound and reports whether setup finished inside it. It is
// idempotent, so it is safe both as the handoff decision and as the release
// on any other exit. The lock settles a disarm and an expiry that land
// together: whichever takes it first decides, and the loser does nothing.
func (b *setupBound) disarm() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.disarmed = true
	b.timer.Stop()
	return !b.expired
}

// finishCall ends the stream once the answer is complete.
//
// A half-close asks the service to finish the call but does not wait for it,
// so the ordinary acknowledgement is given a bounded grace first: resetting
// the call discards whatever the transport has not flushed, which is why it
// is the fallback rather than the first move. Either way the receive half is
// joined, because cancelling the call is what ends a receive still waiting on
// a service that never answers.
func (m *Manager) finishCall(ctx context.Context, cancelCall context.CancelFunc, received <-chan struct{}) {
	grace := time.NewTimer(m.closeGrace)
	defer grace.Stop()

	select {
	case <-received:
		return
	case <-ctx.Done():
	case <-grace.C:
		m.log.Debug("The log stream did not finish in time; resetting it")
	}
	cancelCall()
	<-received
}

// sender is the half of the stream the retrieval writes to.
type sender interface {
	Send(*pb.DeviceLogsMessage) error
}

func (m *Manager) answer(ctx context.Context, stream sender, request *pb.DeviceLogRequest) {
	params, err := devicelogs.DecodeRequest(request)
	if err != nil {
		// A request that cannot be read starts no source work.
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, err.Error())
		return
	}

	// The file source's own rule performs no syscall and opens nothing, so
	// running it before the admission gate costs nothing and duplicates no
	// policy: it is the method the retrieval itself calls.
	var fileReq logs.FileRequest
	if params.Source == devicelogs.SourceFile {
		fileReq = fileRequest(params)
		if err := fileReq.Validate(); err != nil {
			code, message := codeFor(ctx, err)
			m.sendResult(stream, code, message)
			return
		}
	}

	if ctx.Err() != nil {
		// An already-cancelled request must not spend a slot, or a cancelled
		// burst crowds out live ones.
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED, "the retrieval was cancelled")
		return
	}

	select {
	case m.retrievals <- struct{}{}:
		defer func() { <-m.retrievals }()
	default:
		// Deliberately non-queueing: waiting would turn a burst into a backlog
		// of requests the caller may have abandoned, each holding a worker.
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED,
			"device is already serving the maximum number of concurrent log retrievals")
		return
	}

	switch {
	case params.Source == devicelogs.SourceFile:
		m.serveStream(ctx, stream, func(sink logs.Sink) error {
			return m.file.Retrieve(ctx, fileReq, sink)
		})
	case params.Follow:
		req := journalRequest(params)
		m.serveStream(ctx, stream, func(sink logs.Sink) error {
			return m.journal.Follow(ctx, req, sink)
		})
	default:
		m.serveSnapshot(ctx, stream, journalRequest(params))
	}
}

func (m *Manager) serveSnapshot(ctx context.Context, stream sender, req logs.JournalRequest) {
	snapshot, err := m.journal.Snapshot(ctx, req)
	if err != nil {
		code, message := codeFor(ctx, err)
		m.sendResult(stream, code, message)
		return
	}
	if size := contentBytes(snapshot.Lines); size > devicelogs.ResponseByteCeiling {
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RESPONSE_TOO_LARGE,
			"the response would carry more log text than the maximum")
		return
	}
	if err := m.emitContent(stream, snapshot.Lines, snapshot.Truncated); err != nil {
		m.log.Errorf("Failed to send log content: %v", err)
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, errSendFailed.Error())
		return
	}
	// Reaching the line cap is a successful outcome.
	m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, "")
}

func (m *Manager) serveStream(ctx context.Context, stream sender, retrieve func(logs.Sink) error) {
	sink := func(chunk logs.Chunk) error {
		message := &pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Content{
			Content: devicelogs.EncodeResponse(devicelogs.Payload{
				Content:         chunk.Content,
				BacklogComplete: chunk.BacklogComplete,
				Truncated:       chunk.Truncated,
				Rotated:         chunk.Rotated,
			}),
		}}
		if err := stream.Send(message); err != nil {
			return sendFailure(err)
		}
		return nil
	}

	switch err := retrieve(sink); {
	case err == nil:
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, "")
	case stderrors.Is(err, errSendFailed):
		// The source returns its sink's error unchanged, which is what keeps a
		// dying connection from being attributed to the device's files.
		m.log.Errorf("Failed to send log content: %v", err)
		m.sendResult(stream, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, errSendFailed.Error())
	default:
		code, message := codeFor(ctx, err)
		m.sendResult(stream, code, message)
	}
}

// emitContent chunks a finished snapshot with one chunk of lookahead, because
// which chunk turns out to be last cannot be known when it is built.
func (m *Manager) emitContent(stream sender, lines []string, truncated bool) error {
	if len(lines) == 0 {
		// An empty selection sends no content at all; the result alone says
		// the selection was empty.
		return nil
	}

	var (
		held     string
		haveHeld bool
	)
	send := func(chunk string, final bool) error {
		message := &pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Content{
			Content: devicelogs.EncodeResponse(devicelogs.Payload{
				Content:   chunk,
				Truncated: final && truncated,
			}),
		}}
		if err := stream.Send(message); err != nil {
			return sendFailure(err)
		}
		return nil
	}

	flush := func(chunk string) error {
		if haveHeld {
			if err := send(held, false); err != nil {
				return err
			}
		}
		held, haveHeld = chunk, true
		return nil
	}

	var buf []byte
	for _, line := range lines {
		// Terminators travel with their lines, so every chunk ends on a line
		// boundary and no reader buffers waiting for one.
		text := line + "\n"
		for len(text) > 0 {
			if len(buf)+len(text) <= ContentChunkBytes {
				buf = append(buf, text...)
				break
			}
			if len(buf) > 0 {
				if err := flush(string(buf)); err != nil {
					return err
				}
				buf = buf[:0]
				continue
			}
			cut := runeBoundary(text, ContentChunkBytes)
			if err := flush(text[:cut]); err != nil {
				return err
			}
			text = text[cut:]
		}
	}
	if len(buf) > 0 {
		if err := flush(string(buf)); err != nil {
			return err
		}
	}
	if haveHeld {
		return send(held, true)
	}
	return nil
}

func (m *Manager) sendResult(stream sender, code pb.DeviceLogResultCode, message string) {
	err := stream.Send(&pb.DeviceLogsMessage{Message: &pb.DeviceLogsMessage_Result{
		Result: &pb.DeviceLogResult{Code: code, Message: message},
	}})
	if err != nil {
		m.log.Debugf("Failed to send the log result: %v", err)
	}
}
