package logsession

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// callEndTimeout bounds how long a test waits for a session to finish once the
// service has ended the call. Reaching it is a failure, not a slow machine.
const callEndTimeout = 30 * time.Second

// scriptedExecuter answers journalctl from a fixed stdout.
type scriptedExecuter struct {
	executer.Executer
	stdout string
	stderr string
	exit   int
}

func (e *scriptedExecuter) ExecuteWithContext(context.Context, string, ...string) (string, string, int) {
	return e.stdout, e.stderr, e.exit
}

func (e *scriptedExecuter) ExecuteWithBoundedOutputFromDir(context.Context, string, string, []string, int, ...string) (string, string, int) {
	return e.stdout, e.stderr, e.exit
}

// recordingStream captures what the agent sends.
type recordingStream struct {
	mu       sync.Mutex
	messages []*pb.DeviceLogsMessage
	sendErr  error
}

func (s *recordingStream) Send(message *pb.DeviceLogsMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	s.messages = append(s.messages, message)
	return nil
}

func (s *recordingStream) content() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, message := range s.messages {
		if c := message.GetContent(); c != nil {
			b.WriteString(c.GetContent())
		}
	}
	return b.String()
}

func (s *recordingStream) result() *pb.DeviceLogResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, message := range s.messages {
		if r := message.GetResult(); r != nil {
			return r
		}
	}
	return nil
}

func (s *recordingStream) contentMessages() []*pb.DeviceLogContent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*pb.DeviceLogContent
	for _, message := range s.messages {
		if c := message.GetContent(); c != nil {
			out = append(out, c)
		}
	}
	return out
}

// newTestManager builds a manager over a scripted journal and the real file
// source. The file source reads only the compiled-in permitted root, so the
// cases exercised here are the ones that need no writable root; a successful
// file retrieval is covered where the source itself is tested.
func newTestManager(t *testing.T, journalOut string) *Manager {
	t.Helper()
	logger := log.NewPrefixLogger("test")
	journal := NewJournalSource(logger, client.NewJournalctl(&scriptedExecuter{stdout: journalOut}, v1beta1.RootUsername))
	return NewManager(nil, nil, journal, NewFileSource(logger), logger)
}

// newTestManagerWithLog is newTestManager with everything the manager writes
// to its log captured, so a test can assert on what an event records.
func newTestManagerWithLog(t *testing.T, journalOut string) (*Manager, *bytes.Buffer) {
	t.Helper()
	manager := newTestManager(t, journalOut)
	logged := &bytes.Buffer{}
	manager.log.SetOutput(logged)
	manager.log.SetLevel(logrus.TraceLevel)
	return manager, logged
}

func journalLogRequest() *pb.DeviceLogRequest {
	return &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}}}
}

func fileLogRequest(path string) *pb.DeviceLogRequest {
	return &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_File{File: &pb.FileLogParams{Path: path}}}
}

func TestAnswerServesAJournalSnapshot(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\ntwo\n")
	stream := &recordingStream{}

	manager.answer(t.Context(), stream, journalLogRequest())

	require.Equal("one\ntwo\n", stream.content())
	require.NotNil(stream.result())
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, stream.result().GetCode())
}

func TestAnswerSendsNoContentForAnEmptySnapshot(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	stream := &recordingStream{}

	manager.answer(t.Context(), stream, journalLogRequest())

	require.Empty(stream.contentMessages(), "the result alone says the selection was empty")
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, stream.result().GetCode())
}

func TestAnswerMarksTruncationOnTheFinalMessageOnly(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\ntwo\nthree\n")
	stream := &recordingStream{}

	request := journalLogRequest()
	request.MaxLines = int64Ptr(2)
	manager.answer(t.Context(), stream, request)

	messages := stream.contentMessages()
	require.NotEmpty(messages)
	for _, message := range messages[:len(messages)-1] {
		require.False(message.GetTruncated())
	}
	require.True(messages[len(messages)-1].GetTruncated())
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, stream.result().GetCode(),
		"reaching the line cap is a successful outcome")
}

func TestAnswerRefusesAnUndecodableRequest(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	stream := &recordingStream{}

	manager.answer(t.Context(), stream, &pb.DeviceLogRequest{})

	require.Empty(stream.contentMessages(), "a request that cannot be read starts no source work")
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, stream.result().GetCode())
}

func TestAnswerRefusesAPathOutsideThePermittedRoot(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	stream := &recordingStream{}

	manager.answer(t.Context(), stream, fileLogRequest("../../etc/shadow"))

	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_PERMITTED, stream.result().GetCode())
}

func TestAnswerRefusesAnAlreadyCancelledRequest(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stream := &recordingStream{}
	manager.answer(ctx, stream, journalLogRequest())

	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED, stream.result().GetCode())
	require.Equal(MaxConcurrentRetrievals, cap(manager.retrievals)-len(manager.retrievals),
		"a cancelled request must not spend a slot")
}

func TestAnswerRefusesWhenTheDeviceIsAtItsRetrievalLimit(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")
	for i := 0; i < MaxConcurrentRetrievals; i++ {
		manager.retrievals <- struct{}{}
	}

	stream := &recordingStream{}
	manager.answer(t.Context(), stream, journalLogRequest())

	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, stream.result().GetCode())
	require.Contains(stream.result().GetMessage(), "maximum number of concurrent log retrievals")
	require.Empty(stream.contentMessages())
}

func TestAnswerReleasesItsSlot(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")

	manager.answer(t.Context(), &recordingStream{}, journalLogRequest())
	require.Equal(0, len(manager.retrievals), "the slot should be released on every exit path")
}

func TestAnswerReportsASourceThatIsNotThere(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	stream := &recordingStream{}

	manager.answer(t.Context(), stream, fileLogRequest(filepath.Join(logs.PermittedFileRoot, "no-such-log-"+t.Name())))

	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_FOUND, stream.result().GetCode())
}

func TestAnswerDoesNotBlameTheSourceForATransportFailure(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "alpha\nbeta\n")

	stream := &failingAfterContentStream{}
	manager.answer(t.Context(), stream, journalLogRequest())

	require.NotNil(stream.last)
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, stream.last.GetCode())
	require.Contains(stream.last.GetMessage(), "sending log content failed")
}

// failingAfterContentStream refuses content but accepts the result, so a
// transport failure can be observed without losing the outcome.
type failingAfterContentStream struct {
	last *pb.DeviceLogResult
}

func (s *failingAfterContentStream) Send(message *pb.DeviceLogsMessage) error {
	if result := message.GetResult(); result != nil {
		s.last = result
		return nil
	}
	return context.Canceled
}

func TestCodeFor(t *testing.T) {
	testCases := []struct {
		name string
		err  error
		want pb.DeviceLogResultCode
	}{
		{name: "invalid parameters", err: errors.ErrLogInvalidParameters, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED},
		{name: "boot unavailable", err: errors.ErrLogBootUnavailable, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_BOOT_UNAVAILABLE},
		{name: "buffer exceeded", err: errors.ErrLogBufferExceeded, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RESPONSE_TOO_LARGE},
		{name: "scan incomplete", err: errors.ErrLogScanIncomplete, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_DEVICE_TIMEOUT},
		{name: "not found", err: errors.ErrNotFound, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_FOUND},
		{name: "not permitted", err: errors.ErrLogSourceNotPermitted, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_PERMITTED},
		{name: "not a regular file", err: errors.ErrLogSourceNotRegularFile, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_REGULAR_FILE},
		{name: "not text", err: errors.ErrLogSourceNotTextEncoded, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_TEXT_ENCODED},
		{name: "not readable", err: errors.ErrLogSourceNotReadable, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_READABLE},
		{name: "cursor lost", err: errors.ErrLogCursorLost, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED},
		{name: "anything else", err: context.DeadlineExceeded, want: pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED},
	}
	for _, tc := range testCases {
		t.Run("When the device reports "+tc.name+" it should be named on the wire", func(t *testing.T) {
			code, _ := codeFor(context.Background(), tc.err)
			require.Equal(t, tc.want, code)
		})
	}

	t.Run("When the caller has gone it should take precedence over the error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		code, _ := codeFor(ctx, errors.ErrLogSourceNotReadable)
		require.Equal(t, pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED, code)
	})
}

func TestClaimAnswersASessionOnce(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	session := v1beta1.DeviceLogSession{SessionID: "a", ExpiresAt: time.Now().Add(time.Minute)}

	require.True(manager.claim(session))
	require.False(manager.claim(session), "a session already answered should not be answered again")
}

func TestClaimSkipsAnExpiredOrNamelessSession(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")

	require.False(manager.claim(v1beta1.DeviceLogSession{SessionID: ""}))
	require.False(manager.claim(v1beta1.DeviceLogSession{
		SessionID: "stale",
		ExpiresAt: time.Now().Add(-time.Minute),
	}), "an identifier the service will no longer accept is not worth a connection")
}

func TestClaimAcceptsASessionWithoutAnExpiry(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")
	require.True(manager.claim(v1beta1.DeviceLogSession{SessionID: "a"}))
}

func TestSyncAnswersEveryNewSession(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	// The stream never opens, so what is asserted is that each distinct
	// session is attempted exactly once.
	logsClient.EXPECT().Serve(gomock.Any()).Return(nil, context.Canceled).Times(1)
	manager.client = logsClient

	spec := &v1beta1.DeviceSpec{LogSessions: &[]v1beta1.DeviceLogSession{
		{SessionID: "a", ExpiresAt: time.Now().Add(time.Minute)},
		{SessionID: "b", ExpiresAt: time.Now().Add(time.Minute)},
	}}
	require.True(manager.claim(v1beta1.DeviceLogSession{SessionID: "a", ExpiresAt: time.Now().Add(time.Minute)}))
	manager.sync(t.Context(), spec)
	manager.active.Wait()

	manager.mu.Lock()
	defer manager.mu.Unlock()
	require.Contains(manager.known, "a")
	require.Contains(manager.known, "b")
}

func TestSyncToleratesAnAbsentSpec(t *testing.T) {
	manager := newTestManager(t, "")
	manager.sync(t.Context(), nil)
}

func TestRequestTranslationDoesNotValidate(t *testing.T) {
	require := require.New(t)

	params := &devicelogs.Params{
		Source:     devicelogs.SourceJournal,
		Journal:    &devicelogs.JournalParams{Priority: "nonsense", Boot: "nonsense"},
		TailLines:  5,
		LineOffset: int64Ptr(2),
		MaxLines:   7,
	}
	req := journalRequest(params)
	require.Equal(client.JournalPriority("nonsense"), req.Priority,
		"translation should hand the value to the source, which owns the rule")
	require.Equal(client.JournalBoot("nonsense"), req.Boot)
	require.EqualValues(5, req.TailLines)
	require.EqualValues(2, req.LineOffset)
	require.EqualValues(7, req.MaxLines)
	require.Error(req.Validate())

	empty := journalRequest(&devicelogs.Params{Source: devicelogs.SourceJournal})
	require.Equal(client.JournalPriority(""), empty.Priority)
	require.Equal(client.JournalBoot(""), empty.Boot)

	fileReq := fileRequest(&devicelogs.Params{
		Source:     devicelogs.SourceFile,
		File:       &devicelogs.FileParams{Path: "/var/log/messages"},
		LineOffset: int64Ptr(3),
	})
	require.Equal("/var/log/messages", fileReq.Path)
	require.EqualValues(3, fileReq.LineOffset)
}

func TestRuneBoundary(t *testing.T) {
	require := require.New(t)
	require.Equal(2, runeBoundary("ab", 5))
	require.Equal(2, runeBoundary("éé", 3), "a cut should not split a rune")
	require.Equal(4, runeBoundary(strings.Repeat("a", 10), 4))
}

func TestContentBytes(t *testing.T) {
	require.EqualValues(t, 8, contentBytes([]string{"abc", "def"}))
	require.EqualValues(t, 0, contentBytes(nil))
}

func int64Ptr(v int64) *int64 { return &v }

// fakeServeClient is the agent's half of the stream. It records what the agent
// sent, replays the query the service would answer with, and ends the call the
// way the service does: once it has the agent's terminal result, or when the
// caller it was serving has gone, or when the context the call was made with
// is cancelled. The agent sends and receives at the same time, so the record
// is guarded.
type fakeServeClient struct {
	grpc.ClientStream
	query    *pb.DeviceLogsQuery
	queryErr error
	// ended stands for the service finishing the call for its own reason,
	// which is how it reports that the caller has gone.
	ended chan struct{}
	// answering is closed on the agent's first message after the attach, by
	// which point the retrieval holds its slot and has reached its source.
	answering chan struct{}
	// terminal is closed when the agent sends its result. The service returns
	// as soon as it has that record, so this is the ordinary end of the call.
	terminal chan struct{}
	// holdClose withholds that ordinary end, leaving the call open after the
	// result so the fallback teardown can be exercised.
	holdClose bool
	// holdQuery withholds the query, so the call is one the service accepted
	// and then said nothing on. That is what the setup bound exists for.
	holdQuery bool

	mu       sync.Mutex
	ctx      context.Context
	sent     []*pb.DeviceLogsMessage
	received bool
	answered bool
	resulted bool
	drained  bool
	drainErr error
	closed   bool
}

func newFakeServeClient(query *pb.DeviceLogsQuery) *fakeServeClient {
	return &fakeServeClient{
		query:     query,
		ctx:       context.Background(),
		ended:     make(chan struct{}),
		answering: make(chan struct{}),
		terminal:  make(chan struct{}),
	}
}

// serveReturns binds the fake to the context the call is made with, the way a
// real client stream is bound, so cancelling that context ends its receives.
func (c *fakeServeClient) serveReturns(err error) func(context.Context, ...grpc.CallOption) (pb.DeviceLogsService_ServeClient, error) {
	return func(ctx context.Context, _ ...grpc.CallOption) (pb.DeviceLogsService_ServeClient, error) {
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.ctx = ctx
		return c, nil
	}
}

func (c *fakeServeClient) Context() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctx
}

func (c *fakeServeClient) Send(message *pb.DeviceLogsMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, message)
	if !c.answered && message.GetAttach() == nil {
		c.answered = true
		close(c.answering)
	}
	if !c.resulted && message.GetResult() != nil {
		c.resulted = true
		close(c.terminal)
	}
	return nil
}

func (c *fakeServeClient) Recv() (*pb.DeviceLogsQuery, error) {
	c.mu.Lock()
	if c.queryErr != nil {
		err := c.queryErr
		c.mu.Unlock()
		return nil, err
	}
	if !c.received && !c.holdQuery {
		c.received = true
		query := c.query
		c.mu.Unlock()
		return query, nil
	}
	ctx := c.ctx
	// A fake that holds the call open leaves this nil, and a nil channel
	// never fires.
	var acknowledged <-chan struct{}
	if !c.holdClose {
		acknowledged = c.terminal
	}
	c.mu.Unlock()

	// Every later receive waits for the call to end, as a receive on a live
	// stream does.
	select {
	case <-acknowledged:
	case <-c.ended:
	case <-ctx.Done():
		return nil, c.endOfCall(status.FromContextError(ctx.Err()).Err())
	}
	return nil, c.endOfCall(io.EOF)
}

func (c *fakeServeClient) endOfCall(err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drained = true
	c.drainErr = err
	return err
}

func (c *fakeServeClient) CloseSend() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fakeServeClient) messages() []*pb.DeviceLogsMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*pb.DeviceLogsMessage(nil), c.sent...)
}

func (c *fakeServeClient) sendClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// receiveEnded reports that the receive half ran to the end of the call rather
// than being left in flight, and how the call ended.
func (c *fakeServeClient) receiveEnded() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.drained, c.drainErr
}

// awaitClosed waits for ch within the bound, so a regression fails the test
// instead of hanging it.
func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	timer := time.NewTimer(callEndTimeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		require.FailNow(t, "timed out waiting for "+what)
	}
}

// serveInBackground runs one session under ctx and returns a channel closed
// when it ends, so a test can observe the session while it is still open.
func serveInBackground(t *testing.T, ctx context.Context, manager *Manager, id string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.serve(ctx, v1beta1.DeviceLogSession{
			SessionID: id,
			ExpiresAt: time.Now().Add(time.Minute),
		})
	}()
	return done
}

func TestServeClaimsTheSessionThenAnswersTheQuery(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\ntwo\n")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := newFakeServeClient(&pb.DeviceLogsQuery{Request: journalLogRequest()})
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
	manager.client = logsClient

	awaitClosed(t, serveInBackground(t, t.Context(), manager, "session-a"), "the session to end")

	sent := stream.messages()
	require.NotEmpty(sent)
	attach := sent[0].GetAttach()
	require.NotNil(attach, "the first message should claim the session")
	require.Equal("session-a", attach.GetSessionId())
	require.True(stream.sendClosed(), "the stream should be closed when the session ends")
	ended, endErr := stream.receiveEnded()
	require.True(ended, "the receive half should end with an ordinary successful snapshot")
	require.ErrorIs(endErr, io.EOF, "the service acknowledging the result is the ordinary end of the call")
	require.Equal(0, len(manager.retrievals), "the slot should be released on every exit path")

	var content strings.Builder
	var result *pb.DeviceLogResult
	for _, message := range sent[1:] {
		if c := message.GetContent(); c != nil {
			content.WriteString(c.GetContent())
		}
		if r := message.GetResult(); r != nil {
			result = r
		}
	}
	require.Equal("one\ntwo\n", content.String())
	require.NotNil(result)
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, result.GetCode())
}

// TestServeResetsTheCallWhenTheCloseIsNotAcknowledged covers the fallback: a
// service that takes the result but never finishes the call must not pin the
// session's receiver. The result is already recorded before the reset, which
// is the point of letting the ordinary acknowledgement go first.
func TestServeResetsTheCallWhenTheCloseIsNotAcknowledged(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")
	manager.closeGrace = 10 * time.Millisecond

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := newFakeServeClient(&pb.DeviceLogsQuery{Request: journalLogRequest()})
	stream.holdClose = true
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
	manager.client = logsClient

	awaitClosed(t, serveInBackground(t, t.Context(), manager, "unacknowledged"), "the session to end")

	ended, endErr := stream.receiveEnded()
	require.True(ended, "the receive half should be joined, not left in flight")
	require.Equal(codes.Canceled, status.Code(endErr), "the fallback should reset the call")
	require.True(stream.sendClosed(), "the send half should be closed first")
	require.Equal(0, len(manager.retrievals), "the slot should be released on every exit path")

	var content strings.Builder
	var result *pb.DeviceLogResult
	for _, message := range stream.messages()[1:] {
		if c := message.GetContent(); c != nil {
			content.WriteString(c.GetContent())
		}
		if r := message.GetResult(); r != nil {
			result = r
		}
	}
	require.Equal("one\n", content.String(), "the answer is sent before the grace begins")
	require.NotNil(result)
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_OK, result.GetCode())
}

func TestServeStopsWhenTheSessionIsNotAccepted(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := newFakeServeClient(nil)
	stream.queryErr = context.Canceled
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
	manager.client = logsClient

	awaitClosed(t, serveInBackground(t, t.Context(), manager, "rejected"), "the session to end")

	sent := stream.messages()
	require.Len(sent, 1, "a refused claim should start no source work")
	require.NotNil(sent[0].GetAttach())
}

// idleFollowRequest asks to follow a window that has not opened. It is the one
// journal path that starts no child process and emits nothing but its backlog
// marker, so it stands in for an ordinary source that is simply waiting: there
// is no content to send, and so no send that could fail when the call ends.
func idleFollowRequest() *pb.DeviceLogRequest {
	now := time.Now()
	until := devicelogs.FormatTimestamp(now.Add(-time.Hour))
	return &pb.DeviceLogRequest{
		Follow: true,
		Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{
			Since:     &pb.JournalLogParams_SinceTime{SinceTime: devicelogs.FormatTimestamp(now.Add(time.Hour))},
			UntilTime: &until,
		}},
	}
}

func TestServeStopsAnIdleRetrievalWhenTheServiceEndsTheCall(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := newFakeServeClient(&pb.DeviceLogsQuery{Request: idleFollowRequest()})
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
	manager.client = logsClient

	served := serveInBackground(t, t.Context(), manager, "idle")

	// The source is under way with nothing to send, which is where a session
	// whose caller has gone would otherwise stay.
	awaitClosed(t, stream.answering, "the retrieval to reach its source")
	require.Equal(1, len(manager.retrievals), "a running retrieval holds a slot")

	// The service finishes the call, which is how it reports that the caller
	// has gone. Nothing else about the session changes.
	close(stream.ended)
	awaitClosed(t, served, "the session to end after the service finished the call")

	require.Equal(0, len(manager.retrievals), "the idle retrieval should return its slot")
	ended, endErr := stream.receiveEnded()
	require.True(ended, "the receive half should run to the end of the call")
	require.ErrorIs(endErr, io.EOF, "an ordinary service closure, not a reset")
	require.True(stream.sendClosed(), "the send half should be closed")

	sent := stream.messages()
	require.NotEmpty(sent)
	var content []*pb.DeviceLogContent
	var result *pb.DeviceLogResult
	for _, message := range sent[1:] {
		if c := message.GetContent(); c != nil {
			content = append(content, c)
		}
		if r := message.GetResult(); r != nil {
			result = r
		}
	}
	require.Len(content, 1)
	require.True(content[0].GetBacklogComplete(), "the only message should be the marker that the wait began")
	require.Empty(content[0].GetContent(), "the source had no output, so no send could have failed")
	require.NotNil(result)
	require.Equal(pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED, result.GetCode())
}

// TestServeKeepsTheSessionIdentifierOutOfTheLog stands a synthetic marker in
// for the identifier and plants it in the peer's own message too, so what is
// asserted is that neither route puts the value in the log.
func TestServeKeepsTheSessionIdentifierOutOfTheLog(t *testing.T) {
	require := require.New(t)
	const marker = "log-hygiene-marker-0001"

	manager, logged := newTestManagerWithLog(t, "")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := newFakeServeClient(nil)
	stream.queryErr = status.Error(codes.PermissionDenied, "the log session "+marker+" belongs to another device")
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
	manager.client = logsClient

	awaitClosed(t, serveInBackground(t, t.Context(), manager, marker), "the session to end")
	require.False(manager.claim(v1beta1.DeviceLogSession{SessionID: marker, ExpiresAt: time.Now().Add(-time.Minute)}))

	written := logged.String()
	require.NotEmpty(written, "the events under test should have been logged")
	require.NotContains(written, marker,
		"neither the identifier nor the peer's text carrying it belongs in the log")
	require.Contains(written, codes.PermissionDenied.String(),
		"the bounded status the peer refused with is worth keeping")
}

// TestServeReleasesASetupThatCannotFinish covers the call the service accepts
// and then says nothing on. The session must not sit on it: the stream is
// released, no retrieval slot is spent, and the identifier stays out of the
// log. Time is controlled, so the budget and the cancellation each land at a
// known point rather than whenever the machine gets round to them.
func TestServeReleasesASetupThatCannotFinish(t *testing.T) {
	const marker = "setup-bound-marker-0001"

	testCases := []struct {
		name string
		// cancelParent ends the session from above once setup is under way,
		// instead of letting the budget run out.
		cancelParent bool
		// wantBudgetLog is whether the budget is the reason the call ended.
		wantBudgetLog bool
	}{
		{name: "its setup budget runs out", wantBudgetLog: true},
		{name: "the agent's own context is cancelled once setup is under way", cancelParent: true},
	}

	for _, tc := range testCases {
		t.Run("When "+tc.name+" it should release the stream", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				manager, logged := newTestManagerWithLog(t, "")
				manager.setupBudget = 30 * time.Second

				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				stream := newFakeServeClient(&pb.DeviceLogsQuery{Request: journalLogRequest()})
				stream.holdQuery = true
				logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
				logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
				manager.client = logsClient

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				served := serveInBackground(t, ctx, manager, marker)

				// Setup is under way: the attach is sent and the session is
				// waiting for a query that is not coming.
				synctest.Wait()
				require.Len(stream.messages(), 1, "the attach should already be sent")
				require.Equal(0, len(manager.retrievals), "no slot is spent before the query")

				if tc.cancelParent {
					cancel()
				} else {
					// Let the budget, and only the budget, run out.
					time.Sleep(manager.setupBudget)
				}
				<-served

				ended, endErr := stream.receiveEnded()
				require.True(ended, "the receive waiting for the query should have been released")
				require.Equal(codes.Canceled, status.Code(endErr), "the stream should be reset, not left open")
				require.True(stream.sendClosed(), "the send half should be closed")
				require.Len(stream.messages(), 1, "only the attach should have been sent")
				require.Equal(0, len(manager.retrievals), "a setup that never reached its query spends no slot")
				require.Equal(MaxConcurrentRetrievals, cap(manager.retrievals), "admission is unchanged")

				written := logged.String()
				require.NotContains(written, marker, "the identifier is sensitive and stays out of the log")
				if tc.wantBudgetLog {
					require.Contains(written, "ran out of setup time", "the budget should say why it ended")
				} else {
					require.NotContains(written, "ran out of setup time", "the budget is not the reason here")
				}
			})
		})
	}
}

// TestServeDisarmsTheSetupBoundAtTheHandoff runs an ordinary session whose
// setup budget is far shorter than the session itself. Once the query has
// arrived the bound must be gone for good, so a follow keeps running past the
// point the budget would have fired and ends only when the service closes.
func TestServeDisarmsTheSetupBoundAtTheHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		manager, logged := newTestManagerWithLog(t, "")
		manager.setupBudget = 30 * time.Second

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		stream := newFakeServeClient(&pb.DeviceLogsQuery{Request: idleFollowRequest()})
		logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
		logsClient.EXPECT().Serve(gomock.Any()).DoAndReturn(stream.serveReturns(nil))
		manager.client = logsClient

		served := serveInBackground(t, t.Context(), manager, "long-lived")
		<-stream.answering
		synctest.Wait()
		require.Equal(1, len(manager.retrievals), "the retrieval holds its slot")

		// Outlive the budget by a wide margin. An armed bound would have
		// cancelled the call inside this; a disarmed one never will.
		time.Sleep(4 * manager.setupBudget)
		synctest.Wait()
		require.Equal(1, len(manager.retrievals), "the follow should still be running")
		require.NotContains(logged.String(), "ran out of setup time",
			"the bound must not fire once the query has arrived")

		// Only the service ends it, the ordinary way.
		close(stream.ended)
		<-served

		ended, endErr := stream.receiveEnded()
		require.True(ended)
		require.ErrorIs(endErr, io.EOF, "an ordinary service closure, not a reset by the setup bound")
		require.Equal(0, len(manager.retrievals), "the slot is returned")
		require.NotContains(logged.String(), "ran out of setup time")
	})
}

// TestSetupBoundSettlesTimerAgainstDisarm pins both outcomes of the one race
// the bound has to decide.
func TestSetupBoundSettlesTimerAgainstDisarm(t *testing.T) {
	testCases := []struct {
		name string
		// expireFirst lets the budget run out before the handoff disarms.
		expireFirst bool
		// wantInTime is what the handoff should be told.
		wantInTime bool
	}{
		{name: "the handoff gets there first", wantInTime: true},
		{name: "the budget gets there first", expireFirst: true},
	}

	for _, tc := range testCases {
		t.Run("When "+tc.name+" it should be the only one to act", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				const budget = time.Second
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				bound := newSetupBound(budget, cancel)
				if tc.expireFirst {
					time.Sleep(budget)
					synctest.Wait()
				}

				require.Equal(tc.wantInTime, bound.disarm(), "the handoff should learn who won")
				require.Equal(tc.wantInTime, bound.disarm(), "disarming is idempotent")

				// Well past the budget either way: a disarmed bound stays
				// quiet, and an expired one does not fire twice.
				time.Sleep(4 * budget)
				synctest.Wait()
				if tc.wantInTime {
					require.NoError(ctx.Err(), "a disarmed bound must never cancel the call")
				} else {
					require.ErrorIs(ctx.Err(), context.Canceled, "an expired bound cancels the call")
				}
			})
		})
	}
}

func TestSetupBudgetFor(t *testing.T) {
	testCases := []struct {
		name string
		// budget is the manager's configured ceiling.
		budget time.Duration
		// expiresIn is how far ahead the identifier lapses; zero means the
		// session names no expiry at all.
		expiresIn time.Duration
		want      time.Duration
	}{
		{
			name:   "no expiry is named",
			budget: defaultSetupBudget,
			want:   defaultSetupBudget,
		},
		{
			name:      "the identifier outlives the budget",
			budget:    defaultSetupBudget,
			expiresIn: time.Hour,
			want:      defaultSetupBudget,
		},
		{
			name:      "the identifier lapses inside the budget",
			budget:    defaultSetupBudget,
			expiresIn: 30 * time.Second,
			want:      30 * time.Second,
		},
		{
			name:      "the identifier is nearly spent",
			budget:    defaultSetupBudget,
			expiresIn: time.Second,
			want:      minSetupBudget,
		},
		{
			name:      "the identifier has just lapsed",
			budget:    defaultSetupBudget,
			expiresIn: -time.Second,
			want:      minSetupBudget,
		},
		{
			name:      "the configured budget is below the floor",
			budget:    time.Second,
			expiresIn: time.Millisecond,
			want:      time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run("When "+tc.name+" it should bound setup accordingly", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				manager := newTestManager(t, "")
				manager.setupBudget = tc.budget

				var session v1beta1.DeviceLogSession
				if tc.expiresIn != 0 {
					session.ExpiresAt = time.Now().Add(tc.expiresIn)
				}
				got := manager.setupBudgetFor(session)
				require.Equal(tc.want, got)
				require.LessOrEqual(got, tc.budget, "the configured budget is the ceiling")
				require.Positive(got, "the bound must be usable")
			})
		})
	}
}
