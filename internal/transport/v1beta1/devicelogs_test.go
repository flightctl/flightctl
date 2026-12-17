package transportv1beta1

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	devicelogsservice "github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// scriptedLogService returns a fixed response and records what it was asked.
type scriptedLogService struct {
	records []devicelogsservice.Record
	status  domain.Status
	seen    *devicelogsservice.Request
	calls   int
	closed  int
}

func (s *scriptedLogService) GetDeviceLogs(_ context.Context, _ uuid.UUID, _ string, req devicelogsservice.Request) (devicelogsservice.RecordStream, domain.Status) {
	s.calls++
	copied := req
	s.seen = &copied
	if s.status.Code != 0 && s.status.Code != http.StatusOK {
		return nil, s.status
	}
	return &scriptedStream{records: s.records, service: s}, domain.StatusOK()
}

type scriptedStream struct {
	records []devicelogsservice.Record
	service *scriptedLogService
}

func (s *scriptedStream) Next(ctx context.Context) (devicelogsservice.Record, bool) {
	if ctx.Err() != nil {
		return devicelogsservice.Record{}, false
	}
	if len(s.records) == 0 {
		return devicelogsservice.Record{}, false
	}
	next := s.records[0]
	s.records = s.records[1:]
	return next, true
}

func (s *scriptedStream) Close() { s.service.closed++ }

func newLogTransport(service devicelogsservice.Service) *TransportHandler {
	return &TransportHandler{devicelogs: service, converter: convertv1beta1.NewConverter()}
}

func doLogRequest(t *testing.T, service devicelogsservice.Service, query string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev/logs?"+query, nil)
	newLogTransport(service).GetDeviceLogs(recorder, request, "dev", apiv1beta1.GetDeviceLogsParams{
		Source: apiv1beta1.DeviceLogSourceJournal,
	})
	return recorder
}

func bodyLines(t *testing.T, body string) []apiv1beta1.DeviceLogRecord {
	t.Helper()
	var out []apiv1beta1.DeviceLogRecord
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		var record apiv1beta1.DeviceLogRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record))
		out = append(out, record)
	}
	require.NoError(t, scanner.Err())
	return out
}

func TestGetDeviceLogsWritesOneRecordPerLine(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{records: []devicelogsservice.Record{
		{Content: "one\ntwo\n"},
		{Content: "three\n"},
	}}

	recorder := doLogRequest(t, service, "source=journal")

	require.Equal(http.StatusOK, recorder.Code)
	require.Equal(ContentTypeJSONL, recorder.Header().Get("Content-Type"))
	require.Equal("no-store", recorder.Header().Get("Cache-Control"))
	require.Equal(1, service.closed, "the stream should be released when the handler returns")

	lines := strings.Split(strings.TrimSuffix(recorder.Body.String(), "\n"), "\n")
	require.Len(lines, 2, "embedded newlines must not break the framing")

	records := bodyLines(t, recorder.Body.String())
	require.Equal("one\ntwo\n", lo.FromPtr(records[0].Content))
	require.NotNil(records[0].BacklogComplete)
	require.NotNil(records[0].Truncated)
	require.NotNil(records[0].Rotated)
}

func TestGetDeviceLogsDoesNotEscapeLogText(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{records: []devicelogsservice.Record{{Content: "a <b> & c\n"}}}

	recorder := doLogRequest(t, service, "source=journal")
	require.Contains(recorder.Body.String(), "a <b> & c")
	require.NotContains(recorder.Body.String(), `\u003c`, "log text is not HTML and escaping it would change what a reader sees")
}

func TestGetDeviceLogsRendersAnEmptyResultAsOneRecord(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{records: []devicelogsservice.Record{{}}}

	recorder := doLogRequest(t, service, "source=journal")
	require.Equal(http.StatusOK, recorder.Code)
	records := bodyLines(t, recorder.Body.String())
	require.Len(records, 1)
	require.Equal("", lo.FromPtr(records[0].Content))
	require.Nil(records[0].Status)
}

func TestGetDeviceLogsRendersAPreHeaderFailureAsAStatusBody(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{status: domain.NewFailureStatus(
		http.StatusNotFound, devicelogs.ReasonSourceNotFound, "no such file")}

	recorder := doLogRequest(t, service, "source=journal")

	require.Equal(http.StatusNotFound, recorder.Code)
	require.Contains(recorder.Header().Get("Content-Type"), "application/json")
	var status apiv1beta1.Status
	require.NoError(json.Unmarshal(recorder.Body.Bytes(), &status))
	require.Equal("Failure", status.Status)
	require.Equal(devicelogs.ReasonSourceNotFound, status.Reason)
	require.Equal(int32(http.StatusNotFound), status.Code)
}

func TestGetDeviceLogsRendersAPostContentFailureAsATerminalRecord(t *testing.T) {
	require := require.New(t)
	failure := domain.NewFailureStatus(http.StatusBadGateway, devicelogs.ReasonRetrievalFailed, "the device failed")
	service := &scriptedLogService{records: []devicelogsservice.Record{
		{Content: "one\n"},
		{Status: &failure},
	}}

	recorder := doLogRequest(t, service, "source=journal")

	require.Equal(http.StatusOK, recorder.Code, "once content has been sent the status is committed")
	records := bodyLines(t, recorder.Body.String())
	require.Len(records, 2)
	require.Nil(records[1].Content, "a terminal record carries its status alone")
	require.Nil(records[1].Truncated)
	require.NotNil(records[1].Status)
	require.Equal(devicelogs.ReasonRetrievalFailed, records[1].Status.Reason)
}

func TestGetDeviceLogsWritesNothingWhenTheCallerHasGone(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{status: domain.NewFailureStatus(499, devicelogs.ReasonCancelled, "gone")}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev/logs?source=journal", nil).WithContext(ctx)
	newLogTransport(service).GetDeviceLogs(recorder, request, "dev", apiv1beta1.GetDeviceLogsParams{
		Source: apiv1beta1.DeviceLogSourceJournal,
	})

	require.Empty(recorder.Body.String())
}

func TestGetDeviceLogsRefusesAnUnknownParameter(t *testing.T) {
	testCases := []string{"limitBytes=1", "maxBytes=1", "maxLines=1", "tailline=1"}
	for _, query := range testCases {
		t.Run("When "+query+" is supplied it should be refused", func(t *testing.T) {
			require := require.New(t)
			service := &scriptedLogService{}
			recorder := doLogRequest(t, service, "source=journal&"+query)

			require.Equal(http.StatusBadRequest, recorder.Code)
			require.Equal(0, service.calls, "an unknown parameter is refused rather than ignored")
			var status apiv1beta1.Status
			require.NoError(json.Unmarshal(recorder.Body.Bytes(), &status))
			require.Equal(devicelogs.ReasonInvalidParameters, status.Reason)
		})
	}
}

func TestGetDeviceLogsAdmitsTheOrganizationSelector(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{records: []devicelogsservice.Record{{}}}

	recorder := doLogRequest(t, service, "source=journal&"+apiv1beta1.OrganizationIDQueryKey+"=some-org")
	require.Equal(http.StatusOK, recorder.Code)
	require.Equal(1, service.calls)
}

func TestGetDeviceLogsAdmitsEveryDefinedParameter(t *testing.T) {
	require := require.New(t)
	service := &scriptedLogService{records: []devicelogsservice.Record{{}}}

	recorder := doLogRequest(t, service,
		"source=journal&units=a.service&priority=warning&boot=current&path=/var/log/a&follow=false"+
			"&tailLines=10&lineOffset=0&sinceSeconds=60&sinceTime=x&untilTime=y")
	require.Equal(http.StatusOK, recorder.Code)
	require.Equal(1, service.calls)
}

func TestLogRequestPreservesPresenceAndAbsence(t *testing.T) {
	require := require.New(t)

	absent := logRequest(apiv1beta1.GetDeviceLogsParams{Source: apiv1beta1.DeviceLogSourceJournal})
	require.Equal("journal", absent.Source)
	require.Nil(absent.Priority)
	require.Nil(absent.Boot)
	require.Nil(absent.Path)
	require.Nil(absent.TailLines)
	require.Nil(absent.LineOffset)
	require.Nil(absent.SinceSeconds)
	require.Nil(absent.SinceTime)
	require.Nil(absent.UntilTime)
	require.False(absent.Follow)
	require.Empty(absent.Units)

	present := logRequest(apiv1beta1.GetDeviceLogsParams{
		Source:       apiv1beta1.DeviceLogSourceFile,
		Units:        lo.ToPtr([]string{"a.service"}),
		Priority:     lo.ToPtr(""),
		Boot:         lo.ToPtr(apiv1beta1.DeviceLogBootPrevious),
		Path:         lo.ToPtr("/var/log/a"),
		Follow:       lo.ToPtr(true),
		TailLines:    lo.ToPtr(int64(10)),
		LineOffset:   lo.ToPtr(int64(0)),
		SinceSeconds: lo.ToPtr(int64(60)),
		SinceTime:    lo.ToPtr("2026-11-17T09:00:00Z"),
		UntilTime:    lo.ToPtr("2026-11-17T10:00:00Z"),
	})
	require.Equal("file", present.Source)
	require.Equal([]string{"a.service"}, present.Units)
	require.NotNil(present.Priority)
	require.Equal("", *present.Priority, "a parameter supplied empty is present, not absent")
	require.Equal("previous", lo.FromPtr(present.Boot))
	require.Equal("/var/log/a", lo.FromPtr(present.Path))
	require.True(present.Follow)
	require.EqualValues(0, lo.FromPtr(present.LineOffset))
}

func TestTrimParam(t *testing.T) {
	require := require.New(t)
	require.Equal("short", trimParam("short"))
	long := trimParam(strings.Repeat("x", 200))
	require.True(strings.HasSuffix(long, "..."))
	require.Less(len(long), 200)
}

// delayedLogService yields each record after a pause, as a follow stream does.
type delayedLogService struct {
	records []devicelogsservice.Record
	delay   time.Duration
}

func (s *delayedLogService) GetDeviceLogs(context.Context, uuid.UUID, string, devicelogsservice.Request) (devicelogsservice.RecordStream, domain.Status) {
	return &delayedLogStream{records: s.records, delay: s.delay}, domain.StatusOK()
}

type delayedLogStream struct {
	records []devicelogsservice.Record
	delay   time.Duration
}

func (s *delayedLogStream) Next(ctx context.Context) (devicelogsservice.Record, bool) {
	if len(s.records) == 0 {
		return devicelogsservice.Record{}, false
	}
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return devicelogsservice.Record{}, false
	}
	next := s.records[0]
	s.records = s.records[1:]
	return next, true
}

func (s *delayedLogStream) Close() {}

func TestGetDeviceLogsOutlivesTheServerWriteTimeout(t *testing.T) {
	require := require.New(t)
	service := &delayedLogService{
		delay: 300 * time.Millisecond,
		records: []devicelogsservice.Record{
			{Content: "first\n"},
			{Content: "second\n"},
			{Content: "third\n"},
		},
	}
	handler := newLogTransport(service)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.GetDeviceLogs(w, r, "dev", apiv1beta1.GetDeviceLogsParams{Source: apiv1beta1.DeviceLogSourceJournal})
	}))
	// Shorter than the whole stream, longer than any one gap between records.
	server.Config.WriteTimeout = 500 * time.Millisecond
	server.Start()
	defer server.Close()

	response, err := http.Get(server.URL + "/api/v1/devices/dev/logs?source=journal&follow=true")
	require.NoError(err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(err)

	records := bodyLines(t, string(body))
	require.Len(records, 3, "records produced after the server write timeout should still arrive")
	require.Equal("third\n", lo.FromPtr(records[2].Content))
}
