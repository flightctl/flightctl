package devicelogs

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/logsession"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func payload(content string) logsession.Record {
	return logsession.Record{Payload: &devicelogs.Payload{Content: content}}
}

func terminal(code devicelogs.ResultCode, message string) logsession.Record {
	return logsession.Record{Result: &logsession.Result{Code: code, Message: message}}
}

// newSession returns a session whose records a test can script, together with
// a closer that records whether the retrieval was released.
func newSession(t *testing.T, records ...logsession.Record) (*logsession.Session, func(*logsession.Session), *int) {
	t.Helper()
	registry := logsession.NewRegistry()
	request, err := devicelogs.EncodeRequest(&devicelogs.Params{
		Source:  devicelogs.SourceJournal,
		Journal: &devicelogs.JournalParams{},
	})
	require.NoError(t, err)
	session, err := registry.Create(uuid.Nil, "dev", request)
	require.NoError(t, err)
	for _, record := range records {
		session.Records <- record
	}
	closed := 0
	return session, func(s *logsession.Session) { closed++; registry.Close(s) }, &closed
}

func drain(t *testing.T, stream RecordStream) []Record {
	t.Helper()
	var out []Record
	for {
		record, ok := stream.Next(t.Context())
		if !ok {
			return out
		}
		out = append(out, record)
	}
}

func TestOpenStreamFailsBeforeTheHeaderWhenTheFirstMessageIsAFailure(t *testing.T) {
	require := require.New(t)
	session, closeFn, closed := newSession(t, terminal(devicelogs.ResultSourceNotFound, "no such file"))

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Nil(stream)
	require.Equal(int32(http.StatusNotFound), status.Code)
	require.Equal(devicelogs.ReasonSourceNotFound, status.Reason)
	require.Equal("no such file", status.Message)
	require.Equal(1, *closed)
}

func TestOpenStreamTurnsAnEmptyResultIntoOneEmptyRecord(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t, terminal(devicelogs.ResultOK, ""))

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)
	records := drain(t, stream)
	require.Len(records, 1)
	require.Equal("", records[0].Content)
	require.False(records[0].Terminal())
}

func TestStreamDeliversContentAndNoTerminalRecordOnSuccess(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t,
		payload("one\n"),
		payload("two\n"),
		terminal(devicelogs.ResultOK, ""),
	)

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)

	records := drain(t, stream)
	require.Len(records, 2)
	require.Equal("one\n", records[0].Content)
	require.Equal("two\n", records[1].Content)
	for _, record := range records {
		require.False(record.Terminal(), "a successful response carries no terminal record")
	}
}

func TestStreamReportsAFailureAfterContentInBand(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t,
		payload("one\n"),
		terminal(devicelogs.ResultSourceNotReadable, "permission denied"),
	)

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code, "once content exists the response is committed")

	records := drain(t, stream)
	require.Len(records, 2)
	last := records[1]
	require.True(last.Terminal())
	require.Equal(int32(http.StatusUnprocessableEntity), last.Status.Code)
	require.Equal(devicelogs.ReasonSourceNotReadable, last.Status.Reason)
	require.Empty(last.Content)
	require.False(last.Truncated)
}

func TestStreamPassesTheFlagsThrough(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t,
		logsession.Record{Payload: &devicelogs.Payload{Content: "backlog\n"}},
		logsession.Record{Payload: &devicelogs.Payload{BacklogComplete: true}},
		logsession.Record{Payload: &devicelogs.Payload{Content: "live\n", Rotated: true}},
		logsession.Record{Payload: &devicelogs.Payload{Content: "last\n", Truncated: true}},
		terminal(devicelogs.ResultOK, ""),
	)

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)

	records := drain(t, stream)
	require.Len(records, 4)
	require.True(records[1].BacklogComplete)
	require.Empty(records[1].Content, "a transition marker carries no content")
	require.True(records[2].Rotated)
	require.False(records[3].Rotated, "a rotation flag is not sticky")
	require.True(records[3].Truncated)
	require.False(records[3].Terminal(), "reaching the line cap is a success")
}

func TestStreamAppendsAnOutcomeWhenTheDeviceStopsSending(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t, payload("one\n"))

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)
	close(session.Records)

	records := drain(t, stream)
	require.Len(records, 2)
	require.True(records[1].Terminal())
	require.Equal(int32(http.StatusBadGateway), records[1].Status.Code)
	require.Equal(devicelogs.ReasonRetrievalFailed, records[1].Status.Reason)
}

func TestOpenStreamFailsWhenTheDeviceSendsNothingAtAll(t *testing.T) {
	require := require.New(t)
	session, closeFn, closed := newSession(t)
	close(session.Records)

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Nil(stream)
	require.Equal(int32(http.StatusBadGateway), status.Code)
	require.Equal(devicelogs.ReasonRetrievalFailed, status.Reason)
	require.Equal(1, *closed)
}

func TestOpenStreamTimesOutWithinItsBudget(t *testing.T) {
	require := require.New(t)
	session, closeFn, closed := newSession(t)

	started := time.Now()
	stream, status := openStream(t.Context(), session, closeFn, 50*time.Millisecond, devicelogs.ResponseByteCeiling)
	require.Nil(stream)
	require.Equal(int32(http.StatusGatewayTimeout), status.Code)
	require.Equal(devicelogs.ReasonDeviceTimeout, status.Reason)
	require.Less(time.Since(started), 5*time.Second)
	require.Equal(1, *closed)
}

func TestOpenStreamReportsACallerThatHasGone(t *testing.T) {
	require := require.New(t)
	session, closeFn, closed := newSession(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stream, status := openStream(ctx, session, closeFn, time.Minute, devicelogs.ResponseByteCeiling)
	require.Nil(stream)
	require.Equal(int32(statusCodeClientClosedRequest), status.Code)
	require.Equal(devicelogs.ReasonCancelled, status.Reason)
	require.Equal(1, *closed)
}

func TestStreamInventsNoOutcomeWhenTheCallerGoesMidStream(t *testing.T) {
	require := require.New(t)
	session, closeFn, _ := newSession(t, payload("one\n"))

	ctx, cancel := context.WithCancel(t.Context())
	stream, status := openStream(ctx, session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)

	first, ok := stream.Next(ctx)
	require.True(ok)
	require.Equal("one\n", first.Content)

	cancel()
	_, ok = stream.Next(ctx)
	require.False(ok)
}

func TestStreamEnforcesTheResponseCeiling(t *testing.T) {
	require := require.New(t)

	t.Run("When the content exactly reaches the ceiling it should succeed", func(t *testing.T) {
		session, closeFn, _ := newSession(t, payload("abcd"), terminal(devicelogs.ResultOK, ""))
		stream, status := openStream(t.Context(), session, closeFn, time.Second, 4)
		require.Equal(int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(records, 1)
		require.False(records[0].Terminal())
	})

	t.Run("When the first record alone crosses it the failure should precede the header", func(t *testing.T) {
		session, closeFn, _ := newSession(t, payload("abcde"))
		stream, status := openStream(t.Context(), session, closeFn, time.Second, 4)
		require.Nil(stream)
		require.Equal(int32(http.StatusRequestEntityTooLarge), status.Code)
		require.Equal(devicelogs.ReasonResponseTooLarge, status.Reason)
	})

	t.Run("When a later record crosses it the failure should be in band", func(t *testing.T) {
		session, closeFn, _ := newSession(t, payload("abc"), payload("de"))
		stream, status := openStream(t.Context(), session, closeFn, time.Second, 4)
		require.Equal(int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(records, 2)
		require.Equal("abc", records[0].Content)
		require.True(records[1].Terminal())
		require.Equal(int32(http.StatusRequestEntityTooLarge), records[1].Status.Code)
		require.False(records[1].Truncated, "the byte ceiling is a failure, never a truncation")
		require.Empty(records[1].Content, "the crossing record is dropped entirely")
	})
}

func TestStreamCloseIsIdempotent(t *testing.T) {
	require := require.New(t)
	session, closeFn, closed := newSession(t, payload("one\n"))

	stream, status := openStream(t.Context(), session, closeFn, time.Second, devicelogs.ResponseByteCeiling)
	require.Equal(int32(http.StatusOK), status.Code)

	stream.Close()
	stream.Close()
	require.Equal(1, *closed)
}

func TestStatusFromResult(t *testing.T) {
	testCases := []struct {
		code   devicelogs.ResultCode
		status int32
		reason string
	}{
		{devicelogs.ResultRetrievalFailed, http.StatusBadGateway, devicelogs.ReasonRetrievalFailed},
		{devicelogs.ResultSourceNotFound, http.StatusNotFound, devicelogs.ReasonSourceNotFound},
		{devicelogs.ResultBootUnavailable, http.StatusUnprocessableEntity, devicelogs.ReasonBootUnavailable},
		{devicelogs.ResultDeviceTimeout, http.StatusGatewayTimeout, devicelogs.ReasonDeviceTimeout},
		{devicelogs.ResultResponseTooLarge, http.StatusRequestEntityTooLarge, devicelogs.ReasonResponseTooLarge},
		{devicelogs.ResultMethodNotSupported, http.StatusNotImplemented, devicelogs.ReasonCapabilityUnsupported},
		{devicelogs.ResultSourceNotPermitted, http.StatusBadRequest, devicelogs.ReasonSourceNotPermitted},
		{devicelogs.ResultSourceNotRegularFile, http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotRegularFile},
		{devicelogs.ResultSourceNotReadable, http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotReadable},
		{devicelogs.ResultSourceNotTextEncoded, http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotTextEncoded},
	}
	for _, tc := range testCases {
		t.Run("When the device reports "+tc.code.String()+" it should map to "+tc.reason, func(t *testing.T) {
			require := require.New(t)
			status := statusFromResult(&logsession.Result{Code: tc.code})
			require.Equal(tc.status, status.Code)
			require.Equal(tc.reason, status.Reason)
			require.Equal("Failure", status.Status)
			require.NotEmpty(status.Message)
		})
	}
}

func TestStatusFromResultCoversEveryOutcomeADeviceCanReport(t *testing.T) {
	require := require.New(t)
	for _, code := range devicelogs.ResultCodes() {
		switch code {
		case devicelogs.ResultOK, devicelogs.ResultCancelled:
			continue
		}
		status := statusFromResult(&logsession.Result{Code: code})
		require.NotContains(status.Message, "unmapped result code",
			"when %s is added it should be mapped deliberately", code)
	}
}

func TestStatusFromResultHandlesTheAbsentAndTheUnknown(t *testing.T) {
	require := require.New(t)

	absent := statusFromResult(nil)
	require.Equal(int32(http.StatusBadGateway), absent.Code)
	require.Equal(devicelogs.ReasonRetrievalFailed, absent.Reason)

	cancelled := statusFromResult(&logsession.Result{Code: devicelogs.ResultCancelled})
	require.Equal(int32(http.StatusBadGateway), cancelled.Code)
	require.Equal(devicelogs.ReasonRetrievalFailed, cancelled.Reason)

	unspecified := statusFromResult(&logsession.Result{Code: devicelogs.ResultUnspecified})
	require.Contains(unspecified.Message, "unmapped result code")
	require.Less(len(unspecified.Message), 512)

	unknown := statusFromResult(&logsession.Result{Code: devicelogs.ResultCode(strings.Repeat("x", 4096))})
	require.Contains(unknown.Message, "unmapped result code")
	require.Less(len(unknown.Message), 512, "device-supplied text must be bounded before it is quoted")
}

func TestStatusFromResultDoesNotRelayTheDeviceWordingForAnOldAgent(t *testing.T) {
	require := require.New(t)
	status := statusFromResult(&logsession.Result{
		Code:    devicelogs.ResultMethodNotSupported,
		Message: "unknown arm",
	})
	require.Equal(devicelogs.ReasonCapabilityUnsupported, status.Reason)
	require.NotContains(status.Message, "unknown arm")
}

func TestStatusFromResultPreservesTheAgentDiagnostic(t *testing.T) {
	require := require.New(t)
	message := "journalctl logs: requested boot is not present in the journal: code: 1: Failed to look up boot -1"

	status := statusFromResult(&logsession.Result{
		Code:    devicelogs.ResultBootUnavailable,
		Message: message,
	})

	require.Equal(message, status.Message,
		"the diagnostic should not be shortened before it reaches the Logs API response")
}

func TestNewServiceHandlerRequiresItsDependencies(t *testing.T) {
	require := require.New(t)

	_, err := NewServiceHandler(nil, &logsession.Manager{}, 10, logrus.New())
	require.Error(err)
}

func TestUnavailableServiceHandler(t *testing.T) {
	require := require.New(t)
	handler := NewUnavailableServiceHandler()

	stream, status := handler.GetDeviceLogs(t.Context(), uuid.Nil, "dev", Request{Source: "journal"})
	require.Nil(stream)
	require.Equal(int32(http.StatusServiceUnavailable), status.Code)
	require.Equal(devicelogs.ReasonDeviceUnreachable, status.Reason)

	stream, status = handler.GetDeviceLogs(t.Context(), uuid.Nil, "dev", Request{Source: "syslog"})
	require.Nil(stream)
	require.Equal(int32(http.StatusBadRequest), status.Code,
		"a malformed request should be refused before anything about the deployment is mentioned")
	require.Equal(devicelogs.ReasonInvalidParameters, status.Reason)
}

func TestAgentCapability(t *testing.T) {
	testCases := []struct {
		name   string
		device *domain.Device
		want   capability
	}{
		{
			name: "When the device is absent it should be unknown",
			want: capabilityUnknown,
		},
		{
			name:   "When the device has no status it should be unknown",
			device: &domain.Device{},
			want:   capabilityUnknown,
		},
		{
			name:   "When the agent has never reported it should be unknown",
			device: &domain.Device{Status: &domain.DeviceStatus{}},
			want:   capabilityUnknown,
		},
		{
			name: "When a reporting agent omits the capability it should be unsupported",
			device: &domain.Device{Status: &domain.DeviceStatus{
				SystemInfo: domain.DeviceSystemInfo{AgentVersion: "v99.0.0"},
			}},
			want: capabilityUnsupported,
		},
		{
			name: "When the agent explicitly denies support it should be unsupported",
			device: &domain.Device{Status: &domain.DeviceStatus{
				SystemInfo: domain.DeviceSystemInfo{
					AgentVersion:        "v99.0.0",
					DeviceLogsSupported: lo.ToPtr(false),
				},
			}},
			want: capabilityUnsupported,
		},
		{
			name: "When the agent explicitly reports support it should be supported",
			device: &domain.Device{Status: &domain.DeviceStatus{
				SystemInfo: domain.DeviceSystemInfo{
					AgentVersion:        "v1.4.0",
					DeviceLogsSupported: lo.ToPtr(true),
				},
			}},
			want: capabilitySupported,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, agentCapability(tc.device))
		})
	}
}

func TestStatusCapabilityUnsupportedNamesTheRemedy(t *testing.T) {
	require := require.New(t)
	status := statusCapabilityUnsupported("dev")
	require.Equal(int32(http.StatusNotImplemented), status.Code)
	require.Equal(devicelogs.ReasonCapabilityUnsupported, status.Reason)
	require.Contains(status.Message, "upgrade")
	require.Contains(status.Message, "dev")
}

func TestRecordTerminal(t *testing.T) {
	require := require.New(t)
	require.False(Record{Content: "x"}.Terminal())
	require.True(Record{Status: lo.ToPtr(domain.StatusOK())}.Terminal())
}
