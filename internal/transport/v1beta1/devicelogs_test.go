package transportv1beta1

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/google/uuid"
	"github.com/oapi-codegen/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubLogService answers one canned outcome and records the request it was
// given, so the mapping from query parameters onto the service request is
// checked by the same test that checks the framing.
type stubLogService struct {
	stream devicelogs.RecordStream
	status domain.Status
	got    devicelogs.Request
	calls  int
}

func (s *stubLogService) GetDeviceLogs(_ context.Context, _ uuid.UUID, _ string, req devicelogs.Request) (devicelogs.RecordStream, domain.Status) {
	s.calls++
	s.got = req
	return s.stream, s.status
}

// recordedStream replays a fixed sequence of records.
type recordedStream struct {
	records []devicelogs.Record
	closed  bool
}

func (s *recordedStream) Next(context.Context) (devicelogs.Record, bool) {
	if len(s.records) == 0 {
		return devicelogs.Record{}, false
	}
	record := s.records[0]
	s.records = s.records[1:]
	return record, true
}

func (s *recordedStream) Close() { s.closed = true }

func logsHandler(svc devicelogs.Service) *TransportHandler {
	return &TransportHandler{devicelogs: svc, converter: convert.NewConverter()}
}

func serveLogs(t *testing.T, svc devicelogs.Service, query string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?"+query, nil)
	logsHandler(svc).GetDeviceLogs(w, r, "dev-01", api.GetDeviceLogsParams{Source: "journal"})
	return w
}

// bodyLines splits a JSONL body into its records, asserting that each line is
// one complete JSON object.
func bodyLines(t *testing.T, body string) []api.DeviceLogRecord {
	t.Helper()
	var out []api.DeviceLogRecord
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		var record api.DeviceLogRecord
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &record), "line is not one JSON object: %q", scanner.Text())
		out = append(out, record)
	}
	require.NoError(t, scanner.Err())
	return out
}

func TestGetDeviceLogsFraming(t *testing.T) {
	t.Run("When content records are written they should be one JSON object per line", func(t *testing.T) {
		stream := &recordedStream{records: []devicelogs.Record{
			{Content: "Nov 05 09:14:02 dev-01 agent[912]: syncing spec v42\n"},
			{Content: "", BacklogComplete: true},
			{Content: "Nov 05 09:14:07 dev-01 agent[912]: spec v42 applied\n"},
		}}
		svc := &stubLogService{stream: stream, status: domain.StatusOK()}

		w := serveLogs(t, svc, "source=journal")

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, ContentTypeJSONL, w.Header().Get("Content-Type"))
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

		records := bodyLines(t, w.Body.String())
		require.Len(t, records, 3)
		require.NotNil(t, records[0].Content)
		assert.Equal(t, "Nov 05 09:14:02 dev-01 agent[912]: syncing spec v42\n", *records[0].Content)
		require.NotNil(t, records[1].BacklogComplete)
		assert.True(t, *records[1].BacklogComplete)
		assert.True(t, stream.closed, "the stream must be released when the handler returns")
	})

	t.Run("When content carries embedded newlines they should not break the framing", func(t *testing.T) {
		// This is the whole reason the body is JSON per line rather than raw
		// text: one journal entry under the short format can render as several
		// lines, and a reader must still see one record.
		multiline := "Nov 05 09:14:02 dev-01 agent[912]: traceback:\n  line one\n  line two\n"
		svc := &stubLogService{
			stream: &recordedStream{records: []devicelogs.Record{{Content: multiline}}},
			status: domain.StatusOK(),
		}

		w := serveLogs(t, svc, "source=journal")

		assert.Equal(t, 1, strings.Count(w.Body.String(), "\n"), "the body must be exactly one line")
		records := bodyLines(t, w.Body.String())
		require.Len(t, records, 1)
		assert.Equal(t, multiline, *records[0].Content)
	})

	t.Run("When content carries HTML-significant characters they should not be escaped away", func(t *testing.T) {
		content := "<warn> a & b > c\n"
		svc := &stubLogService{
			stream: &recordedStream{records: []devicelogs.Record{{Content: content}}},
			status: domain.StatusOK(),
		}

		w := serveLogs(t, svc, "source=journal")

		// The default encoder escapes '<', '>' and '&' as \u00XX, which for log
		// text is pure bloat: this body is read by a JSON decoder and never
		// interpolated into a document.
		assert.NotContains(t, w.Body.String(), `\u003c`)
		assert.Contains(t, w.Body.String(), `<warn> a & b > c`)
		records := bodyLines(t, w.Body.String())
		assert.Equal(t, content, *records[0].Content)
	})

	t.Run("When every flag is false they should still be written so each line has one shape", func(t *testing.T) {
		svc := &stubLogService{
			stream: &recordedStream{records: []devicelogs.Record{{Content: "x\n"}}},
			status: domain.StatusOK(),
		}

		w := serveLogs(t, svc, "source=journal")

		line := strings.TrimSpace(w.Body.String())
		assert.Contains(t, line, `"backlogComplete":false`)
		assert.Contains(t, line, `"truncated":false`)
		assert.Contains(t, line, `"rotated":false`)
	})

	t.Run("When a valid source has no content it should be 200 with one empty record", func(t *testing.T) {
		svc := &stubLogService{
			stream: &recordedStream{records: []devicelogs.Record{{Content: ""}}},
			status: domain.StatusOK(),
		}

		w := serveLogs(t, svc, "source=journal")

		assert.Equal(t, http.StatusOK, w.Code)
		records := bodyLines(t, w.Body.String())
		require.Len(t, records, 1)
		require.NotNil(t, records[0].Content)
		assert.Equal(t, "", *records[0].Content)
		assert.Nil(t, records[0].Status, "an empty result is a success and carries no reason")
	})
}

func TestGetDeviceLogsErrorTiming(t *testing.T) {
	t.Run("When the service fails before the header it should be an HTTP error with a Status body", func(t *testing.T) {
		svc := &stubLogService{status: domain.NewFailureStatus(
			http.StatusServiceUnavailable, devicelogs.ReasonDeviceUnreachable, "no agent link")}

		w := serveLogs(t, svc, "source=journal")

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
		assert.NotEqual(t, ContentTypeJSONL, w.Header().Get("Content-Type"))

		var status api.Status
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
		assert.Equal(t, "Status", status.Kind)
		assert.Equal(t, "Failure", status.Status)
		assert.Equal(t, int32(http.StatusServiceUnavailable), status.Code)
		assert.Equal(t, devicelogs.ReasonDeviceUnreachable, status.Reason)
	})

	t.Run("When a failure follows content it should be the last record and the status should stay 200", func(t *testing.T) {
		terminal := domain.NewFailureStatus(http.StatusBadGateway, devicelogs.ReasonRetrievalFailed, "journalctl exited with signal 9")
		svc := &stubLogService{
			stream: &recordedStream{records: []devicelogs.Record{
				{Content: "partial\n"},
				{Status: &terminal},
			}},
			status: domain.StatusOK(),
		}

		w := serveLogs(t, svc, "source=journal")

		assert.Equal(t, http.StatusOK, w.Code, "the header cannot be rewritten once content has been sent")
		records := bodyLines(t, w.Body.String())
		require.Len(t, records, 2)

		require.NotNil(t, records[1].Status)
		assert.Equal(t, int32(http.StatusBadGateway), records[1].Status.Code)
		assert.Equal(t, devicelogs.ReasonRetrievalFailed, records[1].Status.Reason)
		assert.Nil(t, records[1].Content, "a terminal record carries no content")
		assert.Nil(t, records[1].Truncated, "truncation marks a success and must not appear on a failure")
	})

	t.Run("When the caller has already gone it should write nothing at all", func(t *testing.T) {
		svc := &stubLogService{status: domain.NewFailureStatus(499, "Cancelled", "the caller is no longer present")}

		w := httptest.NewRecorder()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?source=journal", nil).WithContext(ctx)

		logsHandler(svc).GetDeviceLogs(w, r, "dev-01", api.GetDeviceLogsParams{Source: "journal"})

		assert.Empty(t, w.Body.String())
	})
}

func TestGetDeviceLogsRequestMapping(t *testing.T) {
	t.Run("When every parameter is supplied it should reach the service unchanged", func(t *testing.T) {
		svc := &stubLogService{stream: &recordedStream{}, status: domain.StatusOK()}
		units := []string{"flightctl-agent.service", "sshd@*.service"}
		priority := "warning"
		boot := api.GetDeviceLogsParamsBoot("previous")
		follow := true
		tail := int64(100)
		offset := int64(50)
		since := int64(600)
		sinceTime := "2026-11-30T12:00:00Z"
		untilTime := "2026-11-30T13:00:00Z"

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs", nil)
		logsHandler(svc).GetDeviceLogs(w, r, "dev-01", api.GetDeviceLogsParams{
			Source:       "journal",
			Units:        &units,
			Priority:     &priority,
			Boot:         &boot,
			Follow:       &follow,
			TailLines:    &tail,
			LineOffset:   &offset,
			SinceSeconds: &since,
			SinceTime:    &sinceTime,
			UntilTime:    &untilTime,
		})

		require.Equal(t, 1, svc.calls)
		assert.Equal(t, "journal", svc.got.Source)
		assert.Equal(t, units, svc.got.Units)
		require.NotNil(t, svc.got.Priority)
		assert.Equal(t, "warning", *svc.got.Priority)
		require.NotNil(t, svc.got.Boot)
		assert.Equal(t, "previous", *svc.got.Boot)
		assert.True(t, svc.got.Follow)
		assert.Equal(t, &tail, svc.got.TailLines)
		assert.Equal(t, &offset, svc.got.LineOffset)
		assert.Equal(t, &since, svc.got.SinceSeconds)
		assert.Equal(t, &sinceTime, svc.got.SinceTime, "the bound is passed through unparsed so the service can name it")
		assert.Equal(t, &untilTime, svc.got.UntilTime)
	})

	t.Run("When optional parameters are absent they should stay absent rather than become zero values", func(t *testing.T) {
		svc := &stubLogService{stream: &recordedStream{}, status: domain.StatusOK()}

		serveLogs(t, svc, "source=journal")

		require.Equal(t, 1, svc.calls)
		assert.Nil(t, svc.got.TailLines)
		assert.Nil(t, svc.got.LineOffset, "an absent offset and an explicit zero are different requests")
		assert.Nil(t, svc.got.SinceSeconds)
		assert.Nil(t, svc.got.SinceTime)
		assert.Empty(t, svc.got.Units)
		assert.False(t, svc.got.Follow)
	})

	t.Run("When a file source is requested it should reach the service with its path", func(t *testing.T) {
		svc := &stubLogService{stream: &recordedStream{}, status: domain.StatusOK()}
		path := "/var/log/messages"

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs", nil)
		logsHandler(svc).GetDeviceLogs(w, r, "dev-01", api.GetDeviceLogsParams{Source: "file", Path: &path})

		assert.Equal(t, "file", svc.got.Source)
		require.NotNil(t, svc.got.Path)
		assert.Equal(t, path, *svc.got.Path)
	})
}

func TestGetDeviceLogsRejectsUnknownQueryParameters(t *testing.T) {
	testCases := []struct {
		name  string
		query string
		named string
	}{
		{
			name:  "When a byte limit is sent it should be refused rather than ignored",
			query: "source=journal&limitBytes=1024",
			named: "limitBytes",
		},
		{
			name:  "When a byte limit uses another name it should still be refused",
			query: "source=journal&maxBytes=1024",
			named: "maxBytes",
		},
		{
			name:  "When the line cap is named by a caller it should be refused as the service's own setting",
			query: "source=journal&maxLines=50",
			named: "maxLines",
		},
		{
			name:  "When a parameter is misspelled it should be refused rather than silently dropped",
			query: "source=journal&tailline=20",
			named: "tailline",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubLogService{status: domain.StatusOK()}

			w := serveLogs(t, svc, tc.query)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Zero(t, svc.calls, "a refused request must reach no device")

			var status api.Status
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
			assert.Equal(t, devicelogs.ReasonInvalidParameters, status.Reason)
			assert.Contains(t, status.Message, tc.named)
		})
	}
}

func TestGetDeviceLogsAcceptsEveryDefinedParameter(t *testing.T) {
	// The closed set has to stay in step with the parameters the endpoint
	// defines, or the refusal above starts rejecting legitimate requests.
	stream := &recordedStream{records: []devicelogs.Record{{Content: "x\n"}}}
	svc := &stubLogService{stream: stream, status: domain.StatusOK()}

	w := serveLogs(t, svc,
		"source=journal&units=a.service&units=b.service&priority=info&boot=current"+
			"&follow=false&tailLines=20&lineOffset=5&sinceSeconds=60"+
			"&sinceTime=2026-11-17T09:14:02Z&untilTime=2026-11-17T09:20:00Z")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, svc.calls)
}

func TestGetDeviceLogsAcceptsThePathParameter(t *testing.T) {
	stream := &recordedStream{records: []devicelogs.Record{{Content: "x\n"}}}
	svc := &stubLogService{stream: stream, status: domain.StatusOK()}

	w := serveLogs(t, svc, "source=file&path=/var/log/app.log")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, svc.calls)
}

// bindLogParams binds a query string the way the generated server wrapper
// does, so the presence semantics under test are the real ones and not a
// hand-built struct that assumes the answer.
func bindLogParams(t *testing.T, query string) api.GetDeviceLogsParams {
	t.Helper()
	values := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?"+query, nil).URL.Query()

	var params api.GetDeviceLogsParams
	for _, binding := range []struct {
		name string
		dest any
		kind string
	}{
		{"source", &params.Source, "string"},
		{"units", &params.Units, "array"},
		{"priority", &params.Priority, "string"},
		{"boot", &params.Boot, "string"},
		{"path", &params.Path, "string"},
		{"follow", &params.Follow, "boolean"},
		{"tailLines", &params.TailLines, "integer"},
		{"lineOffset", &params.LineOffset, "integer"},
		{"sinceSeconds", &params.SinceSeconds, "integer"},
		{"sinceTime", &params.SinceTime, "string"},
		{"untilTime", &params.UntilTime, "string"},
	} {
		required := binding.name == "source"
		err := runtime.BindQueryParameterWithOptions("form", true, required, binding.name, values,
			binding.dest, runtime.BindQueryParameterOptions{Type: binding.kind})
		require.NoError(t, err, "binding %q", binding.name)
	}
	return params
}

// TestLogParameterPresenceSurvivesTheHTTPEdge pins the behaviour the service's
// mutual-exclusion rules are decided on. A parameter written with an empty
// value -- "?priority=" -- is a parameter the caller wrote, and it has to
// arrive at the service as present rather than as absent.
func TestLogParameterPresenceSurvivesTheHTTPEdge(t *testing.T) {
	t.Run("When optional string parameters are written empty they should bind as present", func(t *testing.T) {
		params := bindLogParams(t, "source=file&path=&priority=&boot=")

		require.NotNil(t, params.Path)
		require.NotNil(t, params.Priority)
		require.NotNil(t, params.Boot)
		assert.Equal(t, "", *params.Path)
		assert.Equal(t, "", *params.Priority)

		req := logRequest(params)
		require.NotNil(t, req.Path, "an empty path is a path the caller named")
		require.NotNil(t, req.Priority, "an empty priority is a priority the caller named")
		require.NotNil(t, req.Boot)
	})

	t.Run("When optional parameters are omitted they should bind as absent", func(t *testing.T) {
		params := bindLogParams(t, "source=journal")

		req := logRequest(params)
		assert.Nil(t, req.Path)
		assert.Nil(t, req.Priority)
		assert.Nil(t, req.Boot)
		assert.Nil(t, req.TailLines)
		assert.Nil(t, req.LineOffset)
		assert.Empty(t, req.Units)
		assert.False(t, req.Follow)
	})
}

// TestGetDeviceLogsRefusesAtTheEdge drives the real transport, the real
// validation and the real JSON encoder over a real query string.
//
// The service is the stand-in with no dispatch layer, which answers every
// legal request with 503. A 400 therefore proves two things at once: the
// refusal came from validation, and nothing was dispatched to a device.
func TestGetDeviceLogsRefusesAtTheEdge(t *testing.T) {
	testCases := []struct {
		name   string
		query  string
		code   int
		reason string
		names  []string
	}{
		{
			name:   "When a file request carries an explicitly empty journal filter it should be refused",
			query:  "source=file&path=/var/log/messages&priority=",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
			names:  []string{"priority"},
		},
		{
			name:   "When a journal request carries an explicitly empty path it should be refused",
			query:  "source=journal&path=",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
			names:  []string{"path"},
		},
		{
			name:   "When a file request omits the path it should be refused as an incomplete request",
			query:  "source=file",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
			names:  []string{"path"},
		},
		{
			name:   "When a file request writes an empty path it should be an incomplete request",
			query:  "source=file&path=",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
			names:  []string{"path"},
		},
		{
			name:   "When a file path escapes the permitted root it should be refused as not permitted",
			query:  "source=file&path=/etc/shadow",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When a file path carries a parent segment it should be refused as not permitted",
			query:  "source=file&path=/var/log/../../etc/shadow",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
			names:  []string{".."},
		},
		{
			// Shape and root are one answer, not two. A caller who broke a
			// path constraint is told the path is not permitted whichever
			// constraint it was, so they never have to parse the message to
			// find out which.
			name:   "When a file path ends with a separator it should be refused as not permitted",
			query:  "source=file&path=/var/log/sub/",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When a file path is longer than the maximum it should be refused as not permitted",
			query:  "source=file&path=/var/log/" + strings.Repeat("a", 4096),
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When a file path carries a NUL byte it should be refused as not permitted",
			query:  "source=file&path=/var/log/a%00b",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			// The boundary itself is unchanged by that alignment: a path of
			// exactly the maximum still reaches the root check rather than
			// being refused for its length.
			name:   "When a file path is exactly the maximum length it should still be judged on its root",
			query:  "source=file&path=/var/log/" + strings.Repeat("a", 4096-len("/var/log/")),
			code:   http.StatusServiceUnavailable,
			reason: devicelogs.ReasonDeviceUnreachable,
		},
		{
			name:   "When a file request combines lineOffset with follow it should be refused",
			query:  "source=file&path=/var/log/messages&follow=true&lineOffset=0",
			code:   http.StatusBadRequest,
			reason: devicelogs.ReasonInvalidParameters,
			names:  []string{"lineOffset", "follow"},
		},
		{
			name:   "When a file request is legal it should reach dispatch and find none",
			query:  "source=file&path=/var/log/messages&tailLines=10",
			code:   http.StatusServiceUnavailable,
			reason: devicelogs.ReasonDeviceUnreachable,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/devices/dev-01/logs?"+tc.query, nil)
			logsHandler(devicelogs.NewUnavailableServiceHandler()).
				GetDeviceLogs(w, r, "dev-01", bindLogParams(t, tc.query))

			require.Equal(t, tc.code, w.Code, "body: %s", w.Body.String())

			var status api.Status
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
			assert.Equal(t, tc.reason, status.Reason)
			for _, name := range tc.names {
				assert.Contains(t, status.Message, name)
			}
		})
	}
}
