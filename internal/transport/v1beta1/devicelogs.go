package transportv1beta1

import (
	"encoding/json"
	"net/http"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/service/devicelogs"
	"github.com/flightctl/flightctl/internal/transport"
)

// ContentTypeJSONL is the media type of a log response body: one JSON object
// per line. It is not application/json, because the body is a sequence of
// documents rather than one, and a reader that buffered it as a single JSON
// value would have to wait for a stream that may not end.
const ContentTypeJSONL = "application/jsonl"

// GetDeviceLogs serves GET /api/v1/devices/{name}/logs.
//
// It owns the framing and nothing else. Which parameters are legal, which
// failures land before the header and which land in the body, and what status
// and reason each one carries are all decided by the service, so that none of
// it needs an HTTP connection to test.
//
// The response header is written only once the service has returned a stream,
// which it does only once the device's first message has arrived. That is what
// makes the two error forms exclusive rather than racing: before the header a
// failure is an HTTP status with a Status body, and after it the status is
// committed to 200 and the failure is the stream's last record.
//
// (GET /api/v1/devices/{name}/logs)
func (h *TransportHandler) GetDeviceLogs(w http.ResponseWriter, r *http.Request, name string, params apiv1beta1.GetDeviceLogsParams) {
	ctx := r.Context()
	orgId := transport.OrgIDFromContext(ctx)

	stream, status := h.devicelogs.GetDeviceLogs(ctx, orgId, name, logRequest(params))
	if status.Code != http.StatusOK {
		if ctx.Err() != nil {
			// The caller is gone. Writing a header to a connection that has
			// already been closed accomplishes nothing and would log a write
			// error for an outcome nobody is waiting for.
			return
		}
		h.SetResponse(w, nil, status)
		return
	}
	defer stream.Close()

	w.Header().Set("Content-Type", ContentTypeJSONL)
	// A log snapshot is a point-in-time read of a changing source; a cached
	// copy of one is wrong as soon as it is stored.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	encoder := json.NewEncoder(w)
	// Log text is full of '<', '>' and '&', and the encoder's default is to
	// write each of them as a six-byte \u00XX escape. That is pure bloat
	// here: this body is read by a JSON decoder and never interpolated into
	// a document, so the escaping protects nothing and costs a multiple of
	// the content's size.
	encoder.SetEscapeHTML(false)
	flusher, canFlush := w.(http.Flusher)

	for {
		record, ok := stream.Next(ctx)
		if !ok {
			return
		}
		if err := encoder.Encode(logRecord(record)); err != nil {
			// The only way this fails is a connection that has gone away.
			// Returning releases the stream, which cancels the retrieval on
			// the link so the device stops producing for a reader that left.
			return
		}
		if canFlush {
			// Flushed per record so a caller reading the body incrementally
			// sees log lines as they arrive rather than when the buffer
			// happens to fill.
			flusher.Flush()
		}
	}
}

// logRequest maps the query parameters onto the service's request.
//
// The time bounds are passed through as the strings they arrived as, so that
// a malformed instant is reported by the service naming the parameter at
// fault rather than failing the transport's own parameter binding.
func logRequest(params apiv1beta1.GetDeviceLogsParams) devicelogs.Request {
	req := devicelogs.Request{
		Source:       string(params.Source),
		TailLines:    params.TailLines,
		LineOffset:   params.LineOffset,
		SinceSeconds: params.SinceSeconds,
		SinceTime:    params.SinceTime,
		UntilTime:    params.UntilTime,
	}
	if params.Units != nil {
		req.Units = *params.Units
	}
	if params.Priority != nil {
		req.Priority = *params.Priority
	}
	if params.Boot != nil {
		req.Boot = string(*params.Boot)
	}
	if params.Path != nil {
		req.Path = *params.Path
	}
	if params.Follow != nil {
		req.Follow = *params.Follow
	}
	return req
}

// logRecord renders one record as the object that becomes one line of the
// body.
//
// A content record carries all three flags explicitly rather than omitting the
// false ones, so every line of a response has the same shape and a reader need
// not treat an absent flag and a false one as the same thing. A terminal
// record carries the status alone: it is a failure, so it has no content, and
// `truncated` -- which marks a successful cut-off -- must not appear on it.
func logRecord(record devicelogs.Record) apiv1beta1.DeviceLogRecord {
	if record.Terminal() {
		return apiv1beta1.DeviceLogRecord{Status: record.Status}
	}
	return apiv1beta1.DeviceLogRecord{
		Content:         &record.Content,
		BacklogComplete: &record.BacklogComplete,
		Truncated:       &record.Truncated,
		Rotated:         &record.Rotated,
	}
}
