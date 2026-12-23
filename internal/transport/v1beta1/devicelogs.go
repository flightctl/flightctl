package transportv1beta1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	devicelogsservice "github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/flightctl/flightctl/internal/transport"
)

// ContentTypeJSONL is the media type of the log response body.
const ContentTypeJSONL = "application/jsonl"

// logWriteTimeout bounds each write to the client. The server's own write
// deadline is absolute for the response, so a follow stream that waits for new
// records would outlive it; each write instead gets its own window, which
// still frees the handler from a client that stops reading.
const logWriteTimeout = 30 * time.Second

// knownLogParams lists every query parameter this endpoint reads. The
// organization selector is admitted because it is a transport-wide security
// scheme in query position, consumed by middleware upstream; admitting its
// name grants nothing.
var knownLogParams = map[string]bool{
	"source":       true,
	"units":        true,
	"priority":     true,
	"boot":         true,
	"path":         true,
	"follow":       true,
	"tailLines":    true,
	"lineOffset":   true,
	"sinceSeconds": true,
	"sinceTime":    true,
	"untilTime":    true,

	apiv1beta1.OrganizationIDQueryKey: true,
}

// (GET /api/v1/devices/{name}/logs)
func (h *TransportHandler) GetDeviceLogs(w http.ResponseWriter, r *http.Request, name string, params apiv1beta1.GetDeviceLogsParams) {
	ctx := r.Context()
	orgId := transport.OrgIDFromContext(ctx)

	if status := rejectUnknownLogParams(r); status.Code != http.StatusOK {
		h.SetResponse(w, nil, status)
		return
	}

	stream, status := h.devicelogs.GetDeviceLogs(ctx, orgId, name, logRequest(params))
	if status.Code != http.StatusOK {
		if ctx.Err() != nil {
			// There is nobody left to write to.
			return
		}
		h.SetResponse(w, nil, status)
		return
	}
	defer stream.Close()

	// Not every writer supports deadlines (a test recorder does not), and
	// without support the server's own policy applies.
	controller := http.NewResponseController(w)
	extendWriteDeadline := func() {
		_ = controller.SetWriteDeadline(time.Now().Add(logWriteTimeout))
	}

	w.Header().Set("Content-Type", ContentTypeJSONL)
	w.Header().Set("Cache-Control", "no-store")
	// Past this point the response is committed to 200 and every failure is
	// reported in band.
	extendWriteDeadline()
	w.WriteHeader(http.StatusOK)

	encoder := json.NewEncoder(w)
	// Log text is not HTML and escaping it would change what a reader sees.
	encoder.SetEscapeHTML(false)
	flusher, canFlush := w.(http.Flusher)

	for {
		record, ok := stream.Next(ctx)
		if !ok {
			return
		}
		extendWriteDeadline()
		if err := encoder.Encode(h.logRecord(record)); err != nil {
			// Releasing the stream cancels the retrieval on the device.
			return
		}
		if canFlush {
			flusher.Flush()
		}
	}
}

// rejectUnknownLogParams refuses a parameter this endpoint does not read,
// rather than ignoring it: a caller who misspelled a limit would otherwise be
// told nothing and quietly get an unlimited response.
func rejectUnknownLogParams(r *http.Request) domain.Status {
	for name := range r.URL.Query() {
		if !knownLogParams[name] {
			return domain.NewFailureStatus(http.StatusBadRequest, devicelogs.ReasonInvalidParameters,
				fmt.Sprintf("%q is not a parameter of this endpoint", trimParam(name)))
		}
	}
	return domain.StatusOK()
}

func trimParam(name string) string {
	const max = 64
	if len(name) <= max {
		return name
	}
	return strings.ToValidUTF8(name[:max], "") + "..."
}

func logRequest(params apiv1beta1.GetDeviceLogsParams) devicelogsservice.Request {
	req := devicelogsservice.Request{
		Source:       string(params.Source),
		Path:         params.Path,
		TailLines:    params.TailLines,
		LineOffset:   params.LineOffset,
		SinceSeconds: params.SinceSeconds,
		SinceTime:    params.SinceTime,
		UntilTime:    params.UntilTime,
		Priority:     params.Priority,
	}
	if params.Units != nil {
		req.Units = *params.Units
	}
	if params.Follow != nil {
		req.Follow = *params.Follow
	}
	if params.Boot != nil {
		boot := string(*params.Boot)
		req.Boot = &boot
	}
	return req
}

func (h *TransportHandler) logRecord(record devicelogsservice.Record) apiv1beta1.DeviceLogRecord {
	if record.Terminal() {
		// A terminal record carries its status alone: no content, and none of
		// the content flags.
			status := h.converter.Common().StatusFromDomain(*record.Status)
			return apiv1beta1.DeviceLogRecord{Status: &status}
	}
	return apiv1beta1.DeviceLogRecord{
		Content:         &record.Content,
		BacklogComplete: &record.BacklogComplete,
		Truncated:       &record.Truncated,
		Rotated:         &record.Rotated,
	}
}
