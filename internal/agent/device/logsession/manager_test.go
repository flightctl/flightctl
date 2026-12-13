package logsession

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

// fakeServeClient is the agent's half of the stream: it records what the agent
// sent and replays the query the service would answer with.
type fakeServeClient struct {
	grpc.ClientStream
	ctx      context.Context
	query    *pb.DeviceLogsQuery
	queryErr error
	sent     []*pb.DeviceLogsMessage
	received bool
	closed   bool
}

func (c *fakeServeClient) Context() context.Context { return c.ctx }

func (c *fakeServeClient) Send(message *pb.DeviceLogsMessage) error {
	c.sent = append(c.sent, message)
	return nil
}

func (c *fakeServeClient) Recv() (*pb.DeviceLogsQuery, error) {
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	if c.received {
		return nil, io.EOF
	}
	c.received = true
	return c.query, nil
}

func (c *fakeServeClient) CloseSend() error {
	c.closed = true
	return nil
}

func TestServeClaimsTheSessionThenAnswersTheQuery(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\ntwo\n")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := &fakeServeClient{ctx: t.Context(), query: &pb.DeviceLogsQuery{Request: journalLogRequest()}}
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).Return(stream, nil)
	manager.client = logsClient

	manager.serve(t.Context(), v1beta1.DeviceLogSession{SessionID: "session-a", ExpiresAt: time.Now().Add(time.Minute)})

	require.NotEmpty(stream.sent)
	attach := stream.sent[0].GetAttach()
	require.NotNil(attach, "the first message should claim the session")
	require.Equal("session-a", attach.GetSessionId())
	require.True(stream.closed, "the stream should be closed when the session ends")

	var content strings.Builder
	var result *pb.DeviceLogResult
	for _, message := range stream.sent[1:] {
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

func TestServeStopsWhenTheSessionIsNotAccepted(t *testing.T) {
	require := require.New(t)
	manager := newTestManager(t, "one\n")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	stream := &fakeServeClient{ctx: t.Context(), queryErr: context.Canceled}
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).Return(stream, nil)
	manager.client = logsClient

	manager.serve(t.Context(), v1beta1.DeviceLogSession{SessionID: "rejected", ExpiresAt: time.Now().Add(time.Minute)})

	require.Len(stream.sent, 1, "a refused claim should start no source work")
	require.NotNil(stream.sent[0].GetAttach())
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
	stream := &fakeServeClient{
		ctx:      t.Context(),
		queryErr: status.Error(codes.PermissionDenied, "the log session "+marker+" belongs to another device"),
	}
	logsClient := pb.NewMockDeviceLogsServiceClient(ctrl)
	logsClient.EXPECT().Serve(gomock.Any()).Return(stream, nil)
	manager.client = logsClient

	manager.serve(t.Context(), v1beta1.DeviceLogSession{SessionID: marker, ExpiresAt: time.Now().Add(time.Minute)})
	require.False(manager.claim(v1beta1.DeviceLogSession{SessionID: marker, ExpiresAt: time.Now().Add(-time.Minute)}))

	written := logged.String()
	require.NotEmpty(written, "the events under test should have been logged")
	require.NotContains(written, marker,
		"neither the identifier nor the peer's text carrying it belongs in the log")
	require.Contains(written, codes.PermissionDenied.String(),
		"the bounded status the peer refused with is worth keeping")
}
