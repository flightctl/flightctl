package transportv1beta1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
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

	if status := rejectUnknownLogParams(r); status.Code != http.StatusOK {
		h.SetResponse(w, nil, status)
		return
	}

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

// knownLogParams is the closed set of query parameters this endpoint accepts.
// It is the REST half of the link's unknown-member rule, and both halves
// exist for the same reason: a parameter nobody reads is indistinguishable
// from one that was honoured, and the caller finds out only from the answer
// being the wrong size.
var knownLogParams = map[string]bool{
	"source": true, "units": true, "priority": true, "boot": true,
	"path": true, "follow": true, "tailLines": true, "lineOffset": true,
	"sinceSeconds": true, "sinceTime": true, "untilTime": true,

	// The organization selector is not a log parameter, and is listed here
	// only so that refusing unknown parameters does not refuse it. It is the
	// transport-wide credential declared as the orgId security scheme, which
	// every client appends to every request once an organization is
	// configured, and the organization middleware reads and acts on it before
	// this handler runs. Admitting the name changes nothing about who may
	// read what: the authorized organization still reaches the service from
	// the request context, decided upstream, and never from this query.
	apiv1beta1.OrganizationIDQueryKey: true,
}

// rejectUnknownLogParams refuses a request carrying a parameter this endpoint
// does not define.
//
// It is what keeps a byte-denominated limit from coming back by accident.
// There is no limitBytes, no maxBytes and nothing like them: the line cap is
// the deployment's and the byte ceiling is fixed, so a caller who writes one
// is told it does not exist rather than being given a full-size response and
// left to infer that it was ignored. Nothing here is specific to those names
// -- an unknown parameter is refused whatever it is called, which is the only
// form of the rule that a future member cannot slip past.
func rejectUnknownLogParams(r *http.Request) domain.Status {
	for name := range r.URL.Query() {
		if !knownLogParams[name] {
			return domain.NewFailureStatus(http.StatusBadRequest, devicelogs.ReasonInvalidParameters,
				fmt.Sprintf("%q is not a parameter of this endpoint", trimParam(name)))
		}
	}
	return domain.StatusOK()
}

// trimParam bounds a caller-supplied name placed in a diagnostic, so a
// refusal never echoes an unbounded string back.
func trimParam(name string) string {
	const max = 64
	if len(name) <= max {
		return name
	}
	return strings.ToValidUTF8(name[:max], "") + "..."
}

// logRequest maps the query parameters onto the service's request.
//
// The time bounds are passed through as the strings they arrived as, so that
// a malformed instant is reported by the service naming the parameter at
// fault rather than failing the transport's own parameter binding.
func logRequest(params apiv1beta1.GetDeviceLogsParams) devicelogs.Request {
	// The optional scalars are handed over as the pointers they bound to, so
	// that a parameter written with an empty value stays distinguishable from
	// one that was never written. Dereferencing them here would erase exactly
	// the presence the service's mutual-exclusion rules are decided on.
	req := devicelogs.Request{
		Source:       string(params.Source),
		Priority:     params.Priority,
		Boot:         (*string)(params.Boot),
		Path:         params.Path,
		TailLines:    params.TailLines,
		LineOffset:   params.LineOffset,
		SinceSeconds: params.SinceSeconds,
		SinceTime:    params.SinceTime,
		UntilTime:    params.UntilTime,
	}
	if params.Units != nil {
		req.Units = *params.Units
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
