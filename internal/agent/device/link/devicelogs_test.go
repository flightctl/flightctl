package link

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentclient "github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	agentlink "github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
)

const testRequestID = "01JD4M2Q7F0000000000000001"

// recordingResponder captures what a handler emitted for its one request.
//
// Each response is composed and decoded through the real encoders, not
// inspected as a Go value, because two of the properties under test are
// properties of the wire form: that a chunk fits inside the composing bound
// once encoded, and that the strict decoder accepts what the agent builds.
type recordingResponder struct {
	// id is the request this responder answers for, so a test holding
	// several at once composes each one's messages under its own identifier.
	id string

	payloads []devicelogs.Payload
	// wireBytes is the serialized size of each response.
	wireBytes []int

	resultSent bool
	code       protocol.Code
	message    string

	// mu guards everything above, because a session that is still open is
	// observed from the test goroutine while the handler is still writing.
	mu sync.Mutex
}

func (r *recordingResponder) Data(resp *wirepb.Response) error {
	msg, err := protocol.EncodeResponse(r.id, resp)
	if err != nil {
		return err
	}
	env, err := protocol.Decode(msg)
	if err != nil {
		return err
	}
	decoded, err := devicelogs.DecodeResponse(env.LogChunk())
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payloads = append(r.payloads, *decoded)
	r.wireBytes = append(r.wireBytes, len(msg))
	return nil
}

// payloadCount is how many responses have been sent so far, safe to call
// while the handler is still running.
func (r *recordingResponder) payloadCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.payloads)
}

// payloadAt is one data message, safe to call while the handler is still
// running.
func (r *recordingResponder) payloadAt(i int) devicelogs.Payload {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.payloads[i]
}

// sentContent is content so far, safe to call while the handler is still
// running.
func (r *recordingResponder) sentContent() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, p := range r.payloads {
		b.WriteString(p.Content)
	}
	return b.String()
}

func (r *recordingResponder) Result(code protocol.Code, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resultSent {
		return nil
	}
	if _, err := protocol.EncodeResult(r.id, code, message); err != nil {
		return err
	}
	r.resultSent, r.code, r.message = true, code, message
	return nil
}

// content is everything the handler sent, concatenated. Chunk boundaries are
// invisible to a reader, so this is the only thing a caller sees.
func (r *recordingResponder) content() string {
	var b strings.Builder
	for _, p := range r.payloads {
		b.WriteString(p.Content)
	}
	return b.String()
}

// journalReturning builds a Journal whose single journalctl invocation answers
// with the given stdout, stderr and exit code.
func journalReturning(t *testing.T, stdout, stderr string, exitCode int) *logs.Journal {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return(stdout, stderr, exitCode)

	return logs.NewJournal(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")))
}

// logHandler returns the agent's one log handler, built the way the agent
// builds it: once. The manager shares the allowlist unchanged across
// every link it opens, so anything the handler holds -- the admission gate in
// particular -- is held for the life of the agent and not per request, per
// call or per connection. Tests that care about that property reuse the
// handler this returns rather than building a new one per request.
func logHandler(t *testing.T, journal *logs.Journal) agentlink.Handler {
	t.Helper()
	return logHandlerWith(t, journal, NewFileSource(log.NewPrefixLogger("test")))
}

// logHandlerWith is logHandler with an explicit file source, for the cases
// that are about the file half of the dispatch.
func logHandlerWith(t *testing.T, journal *logs.Journal, file *logs.File) agentlink.Handler {
	t.Helper()

	handlers := Handlers(journal, file, log.NewPrefixLogger("test"))
	handler, ok := handlers[protocol.ArmLog]
	require.True(t, ok, "the agent must implement the %s request arm", protocol.ArmLog)
	return handler
}

// logRequest builds a journal log request, applying any adjustments a test
// needs. The journal source is the default because it is the only one this
// build serves.
func logRequest(mutators ...func(*wirepb.LogRequest)) *wirepb.LogRequest {
	req := &wirepb.LogRequest{Source: &wirepb.LogRequest_Journal{Journal: &wirepb.JournalParams{}}}
	for _, m := range mutators {
		m(req)
	}
	return req
}

func journal(mutators ...func(*wirepb.JournalParams)) func(*wirepb.LogRequest) {
	return func(req *wirepb.LogRequest) {
		j := req.GetJournal()
		for _, m := range mutators {
			m(j)
		}
	}
}

// decodeRequest builds one request through the real envelope decoder, so a
// test can never hand the handler a shape the wire would have rejected.
//
// It is separate from running the handler because a request run on another
// goroutine must do its decoding here: require stops the test goroutine and
// may not be called from any other.
func decodeRequest(t *testing.T, id string, log *wirepb.LogRequest) *agentlink.Request {
	t.Helper()

	msg, err := protocol.EncodeRequest(id, &wirepb.Request{Kind: &wirepb.Request_Log{Log: log}})
	require.NoError(t, err)

	env, err := protocol.Decode(msg)
	require.NoError(t, err)

	return &agentlink.Request{ID: env.RequestID, Arm: env.Arm, Msg: env.Request}
}

// invoke runs one request to its terminal result on the calling goroutine.
func invoke(t *testing.T, ctx context.Context, handler agentlink.Handler, id string, params *wirepb.LogRequest) *recordingResponder {
	t.Helper()

	out := &recordingResponder{id: id}
	handler(ctx, decodeRequest(t, id, params), out)
	require.True(t, out.resultSent, "a handler must always fix an outcome")
	return out
}

// runHandler decodes raw params through the envelope and runs the handler.
func runHandler(t *testing.T, ctx context.Context, src *logs.Journal, params *wirepb.LogRequest) *recordingResponder {
	t.Helper()
	return invoke(t, ctx, logHandler(t, src), testRequestID, params)
}

func TestHandlersImplementsOnlyTheLogArm(t *testing.T) {
	// The allowlist is closed. Anything outside it is refused by the link with
	// one MethodNotSupported and never reaches a handler, so the test of that
	// property is that the map has nothing else in it.
	handlers := Handlers(journalReturning(t, "", "", 0), NewFileSource(log.NewPrefixLogger("test")), log.NewPrefixLogger("test"))
	require.Len(t, handlers, 1)
	require.Contains(t, handlers, protocol.ArmLog)
}

func TestDeviceLogsHandlerReturnsTheRequestedLines(t *testing.T) {
	stdout := "line-1\nline-2\nline-3\n"

	out := runHandler(t, context.Background(), journalReturning(t, stdout, "", 0),
		logRequest(journal(func(j *wirepb.JournalParams) { j.Units = []string{"flightctl-agent.service"}; j.Priority = "info" })))

	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, stdout, out.content())
	require.Len(t, out.payloads, 1)
	require.False(t, out.payloads[0].Truncated)
	require.False(t, out.payloads[0].BacklogComplete)
}

func TestDeviceLogsHandlerAppliesTheRenderedLineWindow(t *testing.T) {
	// The window is denominated in rendered lines, and an entry that renders
	// to several lines is several lines here. This asserts the handler hands
	// the window through rather than reinterpreting it.
	stdout := "a-1\na-2\nb-1\nc-1\nc-2\nc-3\n"

	testCases := []struct {
		name   string
		params *wirepb.LogRequest
		want   string
	}{
		{
			name:   "When tailLines is given it should count back from the end",
			params: logRequest(func(r *wirepb.LogRequest) { r.TailLines = proto.Int64(2) }),
			want:   "c-2\nc-3\n",
		},
		{
			name:   "When tailLines and lineOffset are given it should drop the trailing offset first",
			params: logRequest(func(r *wirepb.LogRequest) { r.TailLines = proto.Int64(2); r.LineOffset = proto.Int64(1) }),
			want:   "c-1\nc-2\n",
		},
		{
			name:   "When only lineOffset is given it should skip from the head",
			params: logRequest(func(r *wirepb.LogRequest) { r.LineOffset = proto.Int64(4) }),
			want:   "c-2\nc-3\n",
		},
		{
			name:   "When the offset is past the end it should be an empty success",
			params: logRequest(func(r *wirepb.LogRequest) { r.LineOffset = proto.Int64(99) }),
			want:   "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out := runHandler(t, context.Background(), journalReturning(t, stdout, "", 0), tc.params)
			require.Equal(t, protocol.CodeOK, out.code)
			require.Equal(t, tc.want, out.content())
		})
	}
}

func TestDeviceLogsHandlerSendsNoDataForAnEmptySelection(t *testing.T) {
	out := runHandler(t, context.Background(), journalReturning(t, "", "", 0),
		logRequest(journal(func(j *wirepb.JournalParams) { j.Units = []string{"nothing-matches.service"} })))

	require.Equal(t, protocol.CodeOK, out.code)
	require.Empty(t, out.payloads, "an empty selection is an empty success, not an empty content message")
}

func TestDeviceLogsHandlerChunksLargeSnapshots(t *testing.T) {
	// Enough lines to need several chunks, each line distinguishable so the
	// reassembled text can be compared exactly.
	var source strings.Builder
	const lines = 4000
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&source, "%05d %s\n", i, strings.Repeat("x", 60))
	}

	out := runHandler(t, context.Background(), journalReturning(t, source.String(), "", 0),
		logRequest())

	require.Equal(t, protocol.CodeOK, out.code)
	require.Greater(t, len(out.payloads), 1, "a snapshot this size must span several messages")
	require.Equal(t, source.String(), out.content(), "message boundaries must not change the content")

	for i, p := range out.payloads {
		require.LessOrEqual(t, len(p.Content), ContentChunkBytes, "chunk %d exceeds the chunk bound", i)
		require.True(t, strings.HasSuffix(p.Content, "\n"),
			"chunk %d should end on a newline boundary when whole lines fit", i)
		require.LessOrEqual(t, out.wireBytes[i], protocol.MaxComposedMessageBytes,
			"chunk %d does not fit the composing bound once escaped", i)
	}
}

func TestDeviceLogsHandlerSplitsAnOverlongLineOnARuneBoundary(t *testing.T) {
	// A three-byte rune repeated past the chunk bound, so a naive cut at the
	// bound lands inside a code point.
	const snowman = "☃"
	line := strings.Repeat(snowman, ContentChunkBytes) // 3x the bound in bytes
	source := line + "\n"

	out := runHandler(t, context.Background(), journalReturning(t, source, "", 0),
		logRequest())

	require.Equal(t, protocol.CodeOK, out.code)
	require.Greater(t, len(out.payloads), 1)
	require.Equal(t, source, out.content())

	for i, p := range out.payloads {
		require.True(t, utf8.ValidString(p.Content), "chunk %d was split mid-code-point", i)
		require.LessOrEqual(t, len(p.Content), ContentChunkBytes)
		require.LessOrEqual(t, out.wireBytes[i], protocol.MaxComposedMessageBytes)
	}
	// Everything but the last message is a continuation of the same logical
	// line, and says so by not ending with a newline.
	for i := 0; i < len(out.payloads)-1; i++ {
		require.False(t, strings.HasSuffix(out.payloads[i].Content, "\n"),
			"chunk %d is a continuation and must not end with a newline", i)
	}
	require.True(t, strings.HasSuffix(out.payloads[len(out.payloads)-1].Content, "\n"))
}

func TestDeviceLogsHandlerChunkBoundHoldsAgainstWorstCaseEscaping(t *testing.T) {
	// The chunk bound is sized against the escaped form, so the case that
	// justifies the number is the one where every byte escapes to six: a run
	// of control characters written as \u00XX. If this fits, nothing fits
	// worse.
	source := strings.Repeat("\x01", ContentChunkBytes*3) + "\n"

	out := runHandler(t, context.Background(), journalReturning(t, source, "", 0),
		logRequest())

	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, source, out.content())
	require.Greater(t, len(out.payloads), 1)
	for i, size := range out.wireBytes {
		require.LessOrEqual(t, size, protocol.MaxComposedMessageBytes,
			"chunk %d of worst-case content does not fit the composing bound", i)
	}
}

func TestDeviceLogsHandlerRefusesParametersItCannotServe(t *testing.T) {
	testCases := []struct {
		name   string
		params *wirepb.LogRequest
		want   string
	}{
		{
			name: "When an offset accompanies a follow it should fail the request",
			params: logRequest(func(r *wirepb.LogRequest) {
				r.Follow = true
				r.LineOffset = proto.Int64(0)
			}),
			want: `"line_offset" may not be combined with "follow"`,
		},
		{
			name:   "When a unit pattern is outside the charset it should fail the request",
			params: logRequest(journal(func(j *wirepb.JournalParams) { j.Units = []string{"crio[0-9].service"} })),
			want:   "unsupported character",
		},
		{
			name:   "When the priority is unknown it should fail the request",
			params: logRequest(journal(func(j *wirepb.JournalParams) { j.Priority = "verbose" })),
			want:   "unknown priority",
		},
		{
			name: "When an offset accompanies follow it should fail the request rather than pick a reading",
			params: logRequest(func(r *wirepb.LogRequest) {
				r.Follow = true
				r.LineOffset = proto.Int64(0)
			}),
			want: `"line_offset"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out := runHandler(t, context.Background(), journalReturning(t, "ignored\n", "", 0), tc.params)
			// RetrievalFailed and not MethodNotSupported: the agent does
			// implement this method, and saying otherwise would be read as a
			// capability verdict about the whole method.
			require.Equal(t, protocol.CodeRetrievalFailed, out.code)
			require.Contains(t, out.message, tc.want)
			require.Empty(t, out.payloads, "a refused request must start no source work")
		})
	}
}

func TestDeviceLogsHandlerMapsDeviceFailuresOntoOutcomeCodes(t *testing.T) {
	testCases := []struct {
		name     string
		stderr   string
		exitCode int
		want     protocol.Code
	}{
		{
			name:     "When the requested boot is absent it should report BootUnavailable",
			stderr:   "Failed to look up boot -1: No such boot ID in journal",
			exitCode: 1,
			want:     protocol.CodeBootUnavailable,
		},
		{
			name:     "When journalctl is missing it should report SourceNotFound",
			stderr:   "exec: \"journalctl\": executable file not found in $PATH",
			exitCode: 127,
			want:     protocol.CodeSourceNotFound,
		},
		{
			name:     "When journalctl fails for an unclassified reason it should report RetrievalFailed",
			stderr:   "Permission denied while opening the journal",
			exitCode: 1,
			want:     protocol.CodeRetrievalFailed,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out := runHandler(t, context.Background(),
				journalReturning(t, "", tc.stderr, tc.exitCode),
				logRequest(journal(func(j *wirepb.JournalParams) { j.Boot = "previous" })))

			require.Equal(t, tc.want, out.code)
			require.Empty(t, out.payloads, "a pre-content failure must arrive with no data in front of it")
		})
	}
}

func TestDeviceLogsHandlerReportsAnAgentBudgetAsDeviceTimeout(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	// journalctl that honours the scan deadline rather than answering.
	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(ctx context.Context, _, _ string, _ []string, _ int, _ ...string) (string, string, int) {
			<-ctx.Done()
			return "", "context deadline exceeded", 1
		})

	journal := logs.NewJournal(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")),
		logs.WithScanBudget(50*time.Millisecond))

	out := runHandler(t, context.Background(), journal, logRequest())

	// The agent's own budget, not the caller's: the caller's context is live.
	require.Equal(t, protocol.CodeDeviceTimeout, out.code)
	require.Empty(t, out.payloads)
}

func TestDeviceLogsHandlerReportsCancellationAsCancelled(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	ctx, cancel := context.WithCancel(context.Background())

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(execCtx context.Context, _, _ string, _ []string, _ int, _ ...string) (string, string, int) {
			cancel()
			<-execCtx.Done()
			return "", "context canceled", 1
		})

	journal := logs.NewJournal(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")))

	out := runHandler(t, ctx, journal, logRequest())

	// Cancellation means the originator already fixed this outcome, so
	// whatever the source reported on its way out is a consequence.
	require.Equal(t, protocol.CodeCancelled, out.code)
	require.Empty(t, out.payloads)
}

func TestDeviceLogsHandlerReportsAWorkingBufferOverrunRatherThanTruncating(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	const bufferLimit = 4096
	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		Return(strings.Repeat("a", bufferLimit+1), "", 0)

	journal := logs.NewJournal(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")),
		logs.WithMaxBufferBytes(bufferLimit))

	out := runHandler(t, context.Background(), journal, logRequest())

	require.Equal(t, protocol.CodeResponseTooLarge, out.code)
	require.Empty(t, out.payloads, "the bytes that fit are never returned as a success")
}

// anyJournalParams is a request every one of the admission tests can send,
// since none of them is about the filters.
func anyJournalParams() *wirepb.LogRequest { return logRequest() }

// gatedJournal is a Journal whose journalctl invocations park inside the
// source until the test releases them.
//
// Parking is what makes the admission tests deterministic: a test can hold an
// exact number of snapshots in flight and know they are in flight, rather than
// sleeping and hoping. Nothing here waits on wall-clock time.
type gatedJournal struct {
	journal *logs.Journal

	// entered receives one token per invocation that reached the source.
	entered chan struct{}
	// release is closed to let every parked invocation return successfully.
	release     chan struct{}
	releaseOnce sync.Once
	// calls counts invocations that reached the source, which is how a test
	// tells "refused before any source work" from "ran and failed".
	calls atomic.Int64
}

func newGatedJournal(t *testing.T) *gatedJournal {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	g := &gatedJournal{
		// Buffered past anything these tests start, so an invocation never
		// blocks announcing itself and the fake cannot deadlock the handler.
		entered: make(chan struct{}, 4*MaxConcurrentSnapshots),
		release: make(chan struct{}),
	}

	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(ctx context.Context, _, _ string, _ []string, _ int, _ ...string) (string, string, int) {
			g.calls.Add(1)
			g.entered <- struct{}{}
			select {
			case <-g.release:
				return "line\n", "", 0
			case <-ctx.Done():
				return "", "context canceled", 1
			}
		})

	g.journal = logs.NewJournal(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")))
	// Never leave an invocation parked when the test ends.
	t.Cleanup(g.releaseAll)
	return g
}

// awaitStarted blocks until n invocations have reached the source.
func (g *gatedJournal) awaitStarted(n int) {
	for i := 0; i < n; i++ {
		<-g.entered
	}
}

// releaseAll lets every parked and future invocation answer successfully.
func (g *gatedJournal) releaseAll() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// hold starts n requests on their own goroutines and returns once every one
// of them has reached the source, so on return exactly n slots are taken.
func (g *gatedJournal) hold(t *testing.T, ctx context.Context, handler agentlink.Handler, n int) *heldRequests {
	t.Helper()

	held := &heldRequests{results: make(chan *recordingResponder, n), count: n}
	for i := 0; i < n; i++ {
		req := decodeRequest(t, fmt.Sprintf("held-%02d", i), anyJournalParams())
		out := &recordingResponder{id: req.ID}
		go func() {
			handler(ctx, req, out)
			held.results <- out
		}()
	}
	g.awaitStarted(n)
	return held
}

// heldRequests are requests started on other goroutines and parked in the
// source.
type heldRequests struct {
	results chan *recordingResponder
	count   int
}

// collect waits for every held request to reach its terminal result.
func (h *heldRequests) collect(t *testing.T) []*recordingResponder {
	t.Helper()

	out := make([]*recordingResponder, 0, h.count)
	for i := 0; i < h.count; i++ {
		r := <-h.results
		require.True(t, r.resultSent, "a handler must always fix an outcome")
		out = append(out, r)
	}
	return out
}

func TestDeviceLogsHandlerAdmitsUpToTheConcurrentSnapshotLimit(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	// All of them reach the source before any of them finishes, so the limit
	// admits the whole set rather than serialising it.
	held := g.hold(t, context.Background(), handler, MaxConcurrentSnapshots)
	require.EqualValues(t, MaxConcurrentSnapshots, g.calls.Load())

	g.releaseAll()
	for _, out := range held.collect(t) {
		require.Equal(t, protocol.CodeOK, out.code)
		require.Equal(t, "line\n", out.content())
	}
}

func TestDeviceLogsHandlerRefusesASnapshotBeyondTheConcurrentLimit(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	held := g.hold(t, context.Background(), handler, MaxConcurrentSnapshots)

	// The next request finds every slot taken. It is refused rather than
	// queued, so this returns without the held requests having to finish.
	out := invoke(t, context.Background(), handler, "over-limit", anyJournalParams())

	// RetrievalFailed and not MethodNotSupported: the agent implements this
	// method and is merely busy, and saying otherwise would be read as a
	// capability verdict about the whole method.
	require.Equal(t, protocol.CodeRetrievalFailed, out.code)
	require.Contains(t, out.message, "concurrent log snapshots")
	require.Empty(t, out.payloads, "a refused request must send no page data")
	require.EqualValues(t, MaxConcurrentSnapshots, g.calls.Load(),
		"a refused request must open no source")

	// The refusal fails only its own request: the siblings still complete.
	g.releaseAll()
	for _, sibling := range held.collect(t) {
		require.Equal(t, protocol.CodeOK, sibling.code)
	}
}

func TestDeviceLogsHandlerReclaimsASlotWhenARequestCompletes(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	held := g.hold(t, context.Background(), handler, MaxConcurrentSnapshots)
	g.releaseAll()
	for _, out := range held.collect(t) {
		require.Equal(t, protocol.CodeOK, out.code)
	}

	// The same handler, after the first set has drained: the gate is a count
	// of what is in flight, not a budget spent once for the agent's life.
	out := invoke(t, context.Background(), handler, "after-completion", anyJournalParams())
	require.Equal(t, protocol.CodeOK, out.code)
	require.EqualValues(t, MaxConcurrentSnapshots+1, g.calls.Load())
}

func TestDeviceLogsHandlerReclaimsASlotWhenARequestIsCancelled(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	// Fill every slot with requests that end by cancellation, never by
	// completing: a slot leaked on that path would wedge the device until it
	// restarted.
	ctx, cancel := context.WithCancel(context.Background())
	held := g.hold(t, ctx, handler, MaxConcurrentSnapshots)

	// Confirm the slots really are taken before cancelling them.
	refused := invoke(t, context.Background(), handler, "while-held", anyJournalParams())
	require.Equal(t, protocol.CodeRetrievalFailed, refused.code)

	cancel()
	for _, out := range held.collect(t) {
		require.Equal(t, protocol.CodeCancelled, out.code)
	}

	g.releaseAll()
	out := invoke(t, context.Background(), handler, "after-cancellation", anyJournalParams())
	require.Equal(t, protocol.CodeOK, out.code)
}

func TestDeviceLogsHandlerTakesNoSlotForARequestItRefusesBeforeTheSource(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	// Faults decided before admission must not spend a slot, or a burst of
	// malformed requests would deny service as effectively as a real one.
	testCases := []struct {
		name   string
		params *wirepb.LogRequest
		code   protocol.Code
	}{
		{
			name: "When an offset accompanies follow it should take no slot",
			params: logRequest(func(r *wirepb.LogRequest) {
				r.Follow = true
				r.LineOffset = proto.Int64(0)
			}),
			code: protocol.CodeRetrievalFailed,
		},
		{
			name:   "When tail_lines is zero it should take no slot",
			params: logRequest(func(r *wirepb.LogRequest) { r.TailLines = proto.Int64(0) }),
			code:   protocol.CodeRetrievalFailed,
		},
		{
			name: "When a file path is outside the permitted root it should take no slot",
			params: &wirepb.LogRequest{Source: &wirepb.LogRequest_File{
				File: &wirepb.FileParams{Path: "/etc/shadow"}}},
			code: protocol.CodeSourceNotPermitted,
		},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out := invoke(t, context.Background(), handler, fmt.Sprintf("refused-%02d", i), tc.params)
			require.Equal(t, tc.code, out.code)
		})
	}
	require.Zero(t, g.calls.Load(), "none of these may open a source")

	// Every slot is still free afterwards.
	held := g.hold(t, context.Background(), handler, MaxConcurrentSnapshots)
	g.releaseAll()
	for _, out := range held.collect(t) {
		require.Equal(t, protocol.CodeOK, out.code)
	}
}

func TestDeviceLogsHandlerTakesNoSlotForAnAlreadyCancelledRequest(t *testing.T) {
	g := newGatedJournal(t)
	handler := logHandler(t, g.journal)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// The originator fixed this outcome before the handler ran, so the
	// request is answered without opening a source and without taking a slot.
	out := invoke(t, ctx, handler, "already-cancelled", anyJournalParams())
	require.Equal(t, protocol.CodeCancelled, out.code)
	require.Empty(t, out.payloads)
	require.Zero(t, g.calls.Load(), "an already-cancelled request must open no source")

	held := g.hold(t, context.Background(), handler, MaxConcurrentSnapshots)
	g.releaseAll()
	for _, sibling := range held.collect(t) {
		require.Equal(t, protocol.CodeOK, sibling.code)
	}
}

func TestDeviceLogsHandlerAppliesTheLineCap(t *testing.T) {
	stdout := "line-1\nline-2\nline-3\nline-4\nline-5\n"

	out := runHandler(t, context.Background(), journalReturning(t, stdout, "", 0),
		logRequest(func(r *wirepb.LogRequest) { r.MaxLines = proto.Int64(2) }))

	// A cap reached is a success, and the flag is the only thing that says so.
	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, "line-1\nline-2\n", out.content())
	require.NotEmpty(t, out.payloads)
	require.True(t, out.payloads[len(out.payloads)-1].Truncated)
}

func TestDeviceLogsHandlerMarksOnlyTheFinalMessageTruncated(t *testing.T) {
	// Enough content to need several data messages, with the cap landing
	// beyond all of them: the flag belongs on the last message and on no
	// other, because it means "this is the last content you will get".
	line := strings.Repeat("x", 1024)
	var b strings.Builder
	const lines = 200
	for i := 0; i < lines; i++ {
		b.WriteString(line)
		b.WriteString("\n")
	}

	out := runHandler(t, context.Background(), journalReturning(t, b.String(), "", 0),
		logRequest(func(r *wirepb.LogRequest) { r.MaxLines = proto.Int64(100) }))

	require.Equal(t, protocol.CodeOK, out.code)
	require.Greater(t, len(out.payloads), 1, "the content must span several messages for this to test anything")
	for i, payload := range out.payloads[:len(out.payloads)-1] {
		require.False(t, payload.Truncated, "message %d is not the last one", i)
	}
	require.True(t, out.payloads[len(out.payloads)-1].Truncated)
	require.Equal(t, 100, strings.Count(out.content(), "\n"))
}

func TestDeviceLogsHandlerDoesNotMarkAnUncappedResultTruncated(t *testing.T) {
	// The cap is in force and the result is exactly its size. Nothing was
	// cut, so nothing says it was.
	stdout := "line-1\nline-2\nline-3\n"

	out := runHandler(t, context.Background(), journalReturning(t, stdout, "", 0),
		logRequest(func(r *wirepb.LogRequest) { r.MaxLines = proto.Int64(3) }))

	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, stdout, out.content())
	for _, payload := range out.payloads {
		require.False(t, payload.Truncated)
	}
}

func TestContentBytesCountsDecodedTextOnly(t *testing.T) {
	testCases := []struct {
		name     string
		lines    []string
		expected int64
	}{
		{
			name:     "When there are no lines it should be nothing",
			lines:    nil,
			expected: 0,
		},
		{
			name: "When a line is plain it should be charged its bytes and its terminator",
			// 4 bytes and the newline it will be sent with.
			lines:    []string{"abcd"},
			expected: 5,
		},
		{
			name: "When a line is escape-heavy it should be charged the decoded bytes and not the wire form",
			// A tab is one decoded byte and two wire bytes; the control
			// character is one decoded byte and six. Neither is charged.
			lines:    []string{"a\tb\x01c"},
			expected: 6,
		},
		{
			name: "When a line is multi-byte UTF-8 it should be charged its bytes and not its runes",
			// Three runes of three bytes each, plus the terminator.
			lines:    []string{"日本語"},
			expected: 10,
		},
		{
			name:     "When a line is empty it should still be charged its terminator",
			lines:    []string{"", ""},
			expected: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, contentBytes(tc.lines))
		})
	}
}

// runHandlerAtCeiling runs the real handler with the byte ceiling lowered, so
// the boundary can be crossed without composing a hundred mebibytes.
func runHandlerAtCeiling(t *testing.T, src *logs.Journal, params *wirepb.LogRequest, ceiling int64) *recordingResponder {
	t.Helper()

	req := decodeRequest(t, testRequestID, params)
	out := &recordingResponder{id: req.ID}
	deviceLogsHandler(src, NewFileSource(log.NewPrefixLogger("test")),
		log.NewPrefixLogger("test"), ceiling)(context.Background(), req, out)
	require.True(t, out.resultSent, "a handler must always fix an outcome")
	return out
}

func TestDeviceLogsHandlerByteCeilingBoundary(t *testing.T) {
	// Four lines of eight characters, each charged the terminator it will be
	// sent with: nine bytes a line and 36 bytes of decoded log text in all.
	stdout := "aaaaaaaa\nbbbbbbbb\ncccccccc\ndddddddd\n"
	const exact = 36

	t.Run("When the response is exactly the ceiling it should succeed", func(t *testing.T) {
		out := runHandlerAtCeiling(t, journalReturning(t, stdout, "", 0),
			logRequest(), exact)

		require.Equal(t, protocol.CodeOK, out.code)
		require.Equal(t, stdout, out.content())
	})

	t.Run("When the response is one byte past the ceiling it should fail", func(t *testing.T) {
		out := runHandlerAtCeiling(t, journalReturning(t, stdout, "", 0),
			logRequest(), exact-1)

		require.Equal(t, protocol.CodeResponseTooLarge, out.code)
		require.Empty(t, out.payloads, "a response past the ceiling is a failure, never a shorter success")
	})
}

func TestDeviceLogsHandlerByteCeilingIsAFailureAndNotATruncation(t *testing.T) {
	// The two limits are reached by the same response and must not be
	// confused: the cap would have returned two lines flagged truncated, and
	// the ceiling refuses the whole thing instead.
	stdout := "aaaaaaaa\nbbbbbbbb\ncccccccc\ndddddddd\n"

	out := runHandlerAtCeiling(t, journalReturning(t, stdout, "", 0),
		logRequest(func(r *wirepb.LogRequest) { r.MaxLines = proto.Int64(2) }), 8)

	require.Equal(t, protocol.CodeResponseTooLarge, out.code)
	require.Empty(t, out.payloads)
	for _, payload := range out.payloads {
		require.False(t, payload.Truncated, "truncated marks a success and never a ceiling failure")
	}
}

func TestDeviceLogsHandlerByteCeilingCountsOnlyWhatIsReturned(t *testing.T) {
	// Scanned-but-discarded input is not charged. The journal renders far
	// more than the ceiling; the cap reduces what is returned to well under
	// it, and the request succeeds.
	var b strings.Builder
	for i := 0; i < 500; i++ {
		b.WriteString("aaaaaaaa\n")
	}

	out := runHandlerAtCeiling(t, journalReturning(t, b.String(), "", 0),
		logRequest(func(r *wirepb.LogRequest) { r.MaxLines = proto.Int64(2) }), 18)

	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, "aaaaaaaa\naaaaaaaa\n", out.content())
	require.True(t, out.payloads[len(out.payloads)-1].Truncated)
}

func TestDeviceLogsHandlerByteCeilingIgnoresFramingCost(t *testing.T) {
	// Each line is one tab and its terminator: 8 decoded bytes in all, which
	// the envelope and its members then frame into a larger message. A
	// ceiling of 8 admits them, because the ceiling counts the text a caller
	// asked for and not how the transport frames it.
	stdout := "\t\n\t\n\t\n\t\n"

	out := runHandlerAtCeiling(t, journalReturning(t, stdout, "", 0),
		logRequest(), 8)

	require.Equal(t, protocol.CodeOK, out.code)
	require.Equal(t, stdout, out.content())
}

// TestDeviceLogsFileDispatch covers the file half of the dispatch: that a file
// request reaches the file source at all, and that each outcome it can produce
// arrives as its own reason rather than collapsing into the generic failure.
//
// The source reads only from the permitted root compiled into it, so the cases
// here are the ones whose outcome does not depend on a fixture existing there.
// What a file's content, chunking and flags look like is settled where the
// source itself is tested, against disposable fixture trees.
func TestDeviceLogsFileDispatch(t *testing.T) {
	testCases := []struct {
		name   string
		params *wirepb.LogRequest
		code   protocol.Code
	}{
		{
			name:   "When the path is outside the permitted root it should be refused as not permitted",
			params: fileRequestFor("/etc/shadow"),
			code:   protocol.CodeSourceNotPermitted,
		},
		{
			name:   "When the path carries a parent segment it should be refused as not permitted",
			params: fileRequestFor("/var/log/../../etc/shadow"),
			code:   protocol.CodeSourceNotPermitted,
		},
		{
			name:   "When the path only looks like the permitted root it should be refused as not permitted",
			params: fileRequestFor("/var/logger/messages"),
			code:   protocol.CodeSourceNotPermitted,
		},
		{
			name:   "When the path is relative it should be refused as not permitted",
			params: fileRequestFor("relative/messages"),
			code:   protocol.CodeSourceNotPermitted,
		},
		{
			name:   "When the file does not exist it should be refused as not found",
			params: fileRequestFor("/var/log/flightctl-absent-fixture-fcc1f0c3.log"),
			code:   protocol.CodeSourceNotFound,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			out := &recordingResponder{id: testRequestID}
			handler := logHandler(t, journalReturning(t, "", "", 0))
			handler(context.Background(), decodeRequest(t, testRequestID, tc.params), out)

			require.True(out.resultSent)
			require.Equal(tc.code, out.code)
			require.Empty(out.payloads, "a refused request must send no content")
		})
	}
}

// TestDeviceLogsFileRejectsADirectory needs the permitted root itself to
// exist, which it does on a device and on CI but need not in every build
// environment.
func TestDeviceLogsFileRejectsADirectory(t *testing.T) {
	require := require.New(t)
	if _, err := os.Stat(logs.PermittedFileRoot); err != nil {
		t.Skipf("the permitted root is not present here: %v", err)
	}
	out := &recordingResponder{id: testRequestID}
	handler := logHandler(t, journalReturning(t, "", "", 0))
	handler(context.Background(),
		decodeRequest(t, testRequestID, fileRequestFor(logs.PermittedFileRoot)), out)

	require.True(out.resultSent)
	require.Equal(protocol.CodeSourceNotRegularFile, out.code)
	require.Empty(out.payloads)
}

// TestDeviceLogsFollowIsFileOnly pins which half of follow this build serves.
// A journal follow is refused as a retrieval failure and not as an unsupported
// method, because the agent does implement this method; a file follow reaches
// the source, where the path decides the outcome.
func TestDeviceLogsFollowReachesEitherSource(t *testing.T) {
	t.Run("When the journal is followed it should reach the journal source", func(t *testing.T) {
		require := require.New(t)
		f := newFollowingJournal(t, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		req := startRequest(t, ctx, logHandler(t, f.journal), testRequestID,
			logRequest(func(r *wirepb.LogRequest) { r.Follow = true }))
		// It opened a live read and announced the transition, which is the
		// point: the follow was not refused for naming the journal.
		req.awaitPayloads(t, 1)
		f.awaitLive(t)
		require.True(req.out.payloadAt(0).BacklogComplete)

		cancel()
		require.Equal(protocol.CodeCancelled, req.await(t).code)
	})

	t.Run("When a file is followed it should reach the file source", func(t *testing.T) {
		require := require.New(t)
		out := &recordingResponder{id: testRequestID}
		handler := logHandler(t, journalReturning(t, "", "", 0))
		handler(context.Background(),
			decodeRequest(t, testRequestID,
				func() *wirepb.LogRequest {
					r := fileRequestFor("/var/log/flightctl-absent-fixture-fcc1f0c3.log")
					r.Follow = true
					return r
				}()), out)

		// It got as far as opening the path, which is the point: the follow
		// was not refused for being a follow.
		require.True(out.resultSent)
		require.Equal(protocol.CodeSourceNotFound, out.code)
	})
}

// followingJournal is a Journal whose backlog invocation answers with stdout
// and whose live invocation relays whatever the test writes to it.
//
// The live half is a real child process reading a real pipe, so a quiet
// source is genuinely quiet and an append genuinely arrives while the
// session is open.
type followingJournal struct {
	journal *logs.Journal
	writer  *os.File
	started chan struct{}
	calls   atomic.Int64
}

func newFollowingJournal(t *testing.T, backlog string) *followingJournal {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})

	f := &followingJournal{writer: writer, started: make(chan struct{})}
	mockExec := executer.NewMockExecuter(ctrl)
	mockExec.EXPECT().
		ExecuteWithBoundedOutputFromDir(gomock.Any(), "", gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(context.Context, string, string, []string, int, ...string) (string, string, int) {
			f.calls.Add(1)
			return backlog, "", 0
		})

	var once sync.Once
	mockExec.EXPECT().
		CommandContext(gomock.Any(), gomock.Any(), gomock.Any()).
		AnyTimes().
		DoAndReturn(func(ctx context.Context, _ string, args ...string) *osexec.Cmd {
			cmd := osexec.CommandContext(ctx, "cat")
			cmd.Stdin = reader
			once.Do(func() { close(f.started) })
			return cmd
		})

	f.journal = NewJournalSource(log.NewPrefixLogger("test"),
		agentclient.NewJournalctl(mockExec, v1beta1.Username("")))
	return f
}

func (f *followingJournal) feed(t *testing.T, lines ...string) {
	t.Helper()
	for _, line := range lines {
		_, err := f.writer.WriteString(line + "\n")
		require.NoError(t, err)
	}
}

func (f *followingJournal) awaitLive(t *testing.T) {
	t.Helper()
	select {
	case <-f.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the live journal read never started")
	}
}

// journalFollowParams is a live journal read, the shape most of the follow
// cases below drive.
func journalFollowParams() *wirepb.LogRequest {
	return logRequest(func(r *wirepb.LogRequest) { r.Follow = true })
}

// asyncRequest runs one request on its own goroutine so the test can observe
// a session while it is still open.
type asyncRequest struct {
	out  *recordingResponder
	done chan struct{}
}

func startRequest(t *testing.T, ctx context.Context, handler agentlink.Handler, id string, params *wirepb.LogRequest) *asyncRequest {
	t.Helper()
	req := decodeRequest(t, id, params)
	r := &asyncRequest{out: &recordingResponder{id: id}, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		handler(ctx, req, r.out)
	}()
	return r
}

func (r *asyncRequest) await(t *testing.T) *recordingResponder {
	t.Helper()
	select {
	case <-r.done:
		require.True(t, r.out.resultSent, "a handler must always fix an outcome")
		return r.out
	case <-time.After(15 * time.Second):
		t.Fatal("the request never reached a terminal result")
		return nil
	}
}

func (r *asyncRequest) awaitPayloads(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return r.out.payloadCount() >= n },
		10*time.Second, 5*time.Millisecond, "expected at least %d data messages", n)
}

func TestDeviceLogsHandlerFollowsTheJournal(t *testing.T) {
	require := require.New(t)
	f := newFollowingJournal(t, "alpha\nbravo\n"+agentclient.JournalCursorPrefix+"s=abc;i=2\n")
	handler := logHandler(t, f.journal)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := startRequest(t, ctx, handler, testRequestID, journalFollowParams())

	// Backlog, then the transition, then live content.
	req.awaitPayloads(t, 2)
	require.Equal("alpha\nbravo\n", req.out.payloadAt(0).Content)
	require.Equal(devicelogs.Payload{BacklogComplete: true}, req.out.payloadAt(1),
		"the transition is one empty record carrying only the flag")

	f.feed(t, "charlie")
	req.awaitPayloads(t, 3)
	require.Equal("charlie\n", req.out.payloadAt(2).Content)
	require.NotContains(req.out.sentContent(), agentclient.JournalCursorPrefix,
		"the cursor control line never reaches the wire")

	cancel()
	require.Equal(protocol.CodeCancelled, req.await(t).code)
}

func TestDeviceLogsHandlerReportsALostJournalHandoffAsRetrievalFailed(t *testing.T) {
	require := require.New(t)
	// Rendered entries with no cursor behind them: there is no position to
	// resume from at all, which is the one case that is observable and so the
	// one that is refused.
	f := newFollowingJournal(t, "alpha\nbravo\n")

	out := invoke(t, context.Background(), logHandler(t, f.journal), testRequestID, journalFollowParams())
	require.Equal(protocol.CodeRetrievalFailed, out.code)
	require.Contains(out.message, "cursor")
	require.Empty(out.payloads, "a failed handoff sends no content")
}

func TestDeviceLogsHandlerHoldsASlotForTheLifeOfAJournalFollow(t *testing.T) {
	require := require.New(t)
	f := newFollowingJournal(t, "alpha\n"+agentclient.JournalCursorPrefix+"s=abc;i=1\n")
	handler := logHandler(t, f.journal)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sessions := make([]*asyncRequest, 0, MaxConcurrentSnapshots)
	for i := 0; i < MaxConcurrentSnapshots; i++ {
		r := startRequest(t, ctx, handler, fmt.Sprintf("follow-%02d", i), journalFollowParams())
		r.awaitPayloads(t, 2)
		sessions = append(sessions, r)
	}

	// Every slot is held by an open session, so the next request is refused
	// without waiting for one and without disturbing the sessions.
	refused := invoke(t, context.Background(), handler, "overflow", journalFollowParams())
	require.Equal(protocol.CodeRetrievalFailed, refused.code)
	require.Contains(refused.message, "concurrent log snapshots")

	cancel()
	for _, r := range sessions {
		require.Equal(protocol.CodeCancelled, r.await(t).code)
	}

	// Ending the sessions returns every slot they held.
	done := invoke(t, context.Background(), handler, "after-release", logRequest())
	require.Equal(protocol.CodeOK, done.code)
}

func TestDeviceLogsHandlerCancelsOneFollowWithoutDisturbingASibling(t *testing.T) {
	require := require.New(t)
	f := newFollowingJournal(t, "alpha\n"+agentclient.JournalCursorPrefix+"s=abc;i=1\n")
	handler := logHandler(t, f.journal)

	keepCtx, keepCancel := context.WithCancel(context.Background())
	defer keepCancel()
	stopCtx, stopCancel := context.WithCancel(context.Background())

	keep := startRequest(t, keepCtx, handler, "sibling-keep", journalFollowParams())
	stop := startRequest(t, stopCtx, handler, "sibling-stop", journalFollowParams())
	keep.awaitPayloads(t, 2)
	stop.awaitPayloads(t, 2)

	stopCancel()
	require.Equal(protocol.CodeCancelled, stop.await(t).code)

	// The surviving session is still open and still delivering.
	f.feed(t, "after the cancel")
	keep.awaitPayloads(t, 3)
	require.Contains(keep.out.payloadAt(2).Content, "after the cancel")

	keepCancel()
	require.Equal(protocol.CodeCancelled, keep.await(t).code)
}

func TestDeviceLogsHandlerAnnouncesAnEmptyJournalBacklogAtOnce(t *testing.T) {
	require := require.New(t)
	f := newFollowingJournal(t, "")
	handler := logHandler(t, f.journal)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := startRequest(t, ctx, handler, testRequestID, journalFollowParams())

	req.awaitPayloads(t, 1)
	require.Equal(devicelogs.Payload{BacklogComplete: true}, req.out.payloadAt(0),
		"an empty backlog announces the transition and nothing else")
	f.awaitLive(t)

	f.feed(t, "the first match")
	req.awaitPayloads(t, 2)
	require.Equal("the first match\n", req.out.payloadAt(1).Content)

	cancel()
	require.Equal(protocol.CodeCancelled, req.await(t).code)
}

// fileRequestFor builds a file log request for the given path.
func fileRequestFor(path string) *wirepb.LogRequest {
	return &wirepb.LogRequest{Source: &wirepb.LogRequest_File{File: &wirepb.FileParams{Path: path}}}
}

// invocationRecorder is an executer that records every invocation made
// through it and starts nothing.
//
// The executer is the one dependency the agent's log sources have that can
// start a process: the journal source is handed one, and the file source is
// constructed without one. Recording every method of the interface therefore
// says, for one request, whether the retrieval reached for that seam at all.
type invocationRecorder struct {
	// stdout is what a recorded bounded read answers with, so the journal
	// half of a test can succeed and act as a control.
	stdout string

	mu    sync.Mutex
	calls [][]string
}

// record keeps one invocation as the command followed by its arguments, which
// is the shape a caller would have to build to start a process.
func (r *invocationRecorder) record(command string, args []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{command}, args...))
}

func (r *invocationRecorder) invocations() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, 0, len(r.calls))
	for _, call := range r.calls {
		out = append(out, append([]string(nil), call...))
	}
	return out
}

func (r *invocationRecorder) CommandContext(ctx context.Context, command string, args ...string) *osexec.Cmd {
	r.record(command, args)
	// Nothing in these tests follows a journal, so this is only reached if a
	// retrieval that should not start a process does. Returning a command
	// that reads an empty input keeps the count, not the panic, as the thing
	// that fails the test.
	cmd := osexec.CommandContext(ctx, "cat")
	cmd.Stdin = strings.NewReader("")
	return cmd
}

func (r *invocationRecorder) Execute(command string, args ...string) (string, string, int) {
	r.record(command, args)
	return r.stdout, "", 0
}

func (r *invocationRecorder) ExecuteWithContext(_ context.Context, command string, args ...string) (string, string, int) {
	r.record(command, args)
	return r.stdout, "", 0
}

func (r *invocationRecorder) ExecuteWithContextFromDir(_ context.Context, _ string, command string, args []string, _ ...string) (string, string, int) {
	r.record(command, args)
	return r.stdout, "", 0
}

func (r *invocationRecorder) ExecuteWithBoundedOutputFromDir(_ context.Context, _ string, command string, args []string, _ int, _ ...string) (string, string, int) {
	r.record(command, args)
	return r.stdout, "", 0
}

// TestDeviceLogsFileRetrievalMakesNoProcessInvocation watches the executer
// across both halves of the dispatch.
//
// What it establishes is bounded, and worth stating exactly: for these
// requests, a journal retrieval reaches the executer with one discrete
// argument vector, and a file retrieval reaches it not at all. It observes
// the seam the agent is given, so it says nothing about a caller that reached
// past that seam, and nothing about what the process a journal read does
// start goes on to do. The import guard beside the file source covers the one
// way the file half could reach past it.
func TestDeviceLogsFileRetrievalMakesNoProcessInvocation(t *testing.T) {
	recorder := &invocationRecorder{stdout: "line-1\n"}
	handler := logHandlerWith(t,
		logs.NewJournal(log.NewPrefixLogger("test"),
			agentclient.NewJournalctl(recorder, v1beta1.Username(""))),
		NewFileSource(log.NewPrefixLogger("test")))

	// The control. Without it, a recorder that observed nothing at all would
	// make every assertion below pass for the wrong reason.
	journal := invoke(t, context.Background(), handler, "journal-read",
		logRequest(journal(func(j *wirepb.JournalParams) {
			j.Units = []string{"flightctl-agent.service"}
			j.Priority = "info"
		})))
	require.Equal(t, protocol.CodeOK, journal.code)
	require.Equal(t, "line-1\n", journal.content())

	recorded := recorder.invocations()
	require.Len(t, recorded, 1, "a journal read is one invocation")
	require.True(t, filepath.IsAbs(recorded[0][0]),
		"the command is named by an absolute path rather than looked up on a search path: %q", recorded[0][0])
	require.Equal(t, "journalctl", filepath.Base(recorded[0][0]))

	// The filters arrive as discrete arguments, each flag and value its own
	// element. The scan's own upper bound closes the vector; it is checked
	// for being a rendered instant rather than for a value, because the value
	// is whenever the scan started.
	argv := recorded[0][1:]
	require.Len(t, argv, 10)
	require.Equal(t, []string{
		"--no-pager", "--quiet", "-o", "short",
		"-u", "flightctl-agent.service",
		"-p", "6",
		"--until",
	}, argv[:9])
	_, err := time.ParseInLocation("2006-01-02 15:04:05.000000 UTC", argv[9], time.UTC)
	require.NoError(t, err, "the upper bound is a rendered instant: %q", argv[9])

	// Both halves of the file dispatch, each reaching the source: the reason
	// is the one the open produced, not the one validation would have.
	for _, tc := range []struct {
		name   string
		params *wirepb.LogRequest
	}{
		{
			name:   "read",
			params: fileRequestFor("/var/log/flightctl-absent-fixture-fcc1f0c3.log"),
		},
		{
			name: "follow",
			params: func() *wirepb.LogRequest {
				r := fileRequestFor("/var/log/flightctl-absent-fixture-fcc1f0c3.log")
				r.Follow = true
				return r
			}(),
		},
	} {
		t.Run("When a file "+tc.name+" is dispatched it should make no invocation", func(t *testing.T) {
			require := require.New(t)
			before := len(recorder.invocations())

			out := invoke(t, context.Background(), handler, "file-"+tc.name, tc.params)
			require.Equal(protocol.CodeSourceNotFound, out.code,
				"the request must reach the open, or it proves nothing about reading")

			require.Len(recorder.invocations(), before,
				"a file retrieval must not reach the executer")
		})
	}
}
