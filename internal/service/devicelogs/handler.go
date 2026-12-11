package devicelogs

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink"
	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/proto"
)

// FirstMessageBudget bounds the wait for the agent's first message, measured
// from the moment the request was accepted.
//
// It is a compiled constant and not a configuration key, and it is the only
// deadline this service imposes on a request. Its size is derived rather than
// chosen: the agent's own initial-scan budget is 60 s, so anything shorter
// would fail requests the agent was still legitimately assembling, and the
// margin above it covers the link round trip and a forwarding hop.
//
// It is not a follow timer and not an inactivity timeout. It stops at the
// first message, after which a healthy session may be as quiet and as
// long-lived as its source makes it.
const FirstMessageBudget = 90 * time.Second

// ServiceHandler retrieves device logs over the agent link.
type ServiceHandler struct {
	devices    device.Service
	dispatcher *agentlink.Dispatcher
	maxLines   int64
	log        logrus.FieldLogger
}

var _ Service = (*ServiceHandler)(nil)

// NewServiceHandler returns the device log service. The dispatcher is the
// replica's own: it decides whether the device's link is one this process
// holds and forwards to the replica that does when it is not.
//
// maxLines is service.deviceLogs.maxLines, and a value below 1 selects the
// default. It travels with every request rather than being compiled into the
// agent, so changing it is a service-side change that takes effect on the
// next request without touching a single device.
func NewServiceHandler(devices device.Service, dispatcher *agentlink.Dispatcher, maxLines int64, log logrus.FieldLogger) (*ServiceHandler, error) {
	if devices == nil {
		return nil, fmt.Errorf("device service is required")
	}
	if dispatcher == nil {
		return nil, fmt.Errorf("agent link dispatcher is required")
	}
	if log == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if maxLines < 1 {
		maxLines = wire.DefaultMaxLines
	}
	return &ServiceHandler{devices: devices, dispatcher: dispatcher, maxLines: maxLines, log: log}, nil
}

// UnavailableServiceHandler stands in where this process has no agent link
// dispatch layer to retrieve over.
//
// That is a composition fact, not a device fact, so it is reported rather than
// left to present as a nil service that panics on the first request. It still
// validates, because a caller who sent a malformed request should be told so
// whichever way the service is composed, and because answering 503 to a
// request that was never going to be legal would send them looking at the
// device.
type UnavailableServiceHandler struct{}

var _ Service = (*UnavailableServiceHandler)(nil)

// NewUnavailableServiceHandler returns the stand-in service. It belongs only
// where the agent-facing server is not part of this process: a deployment that
// serves callers without it cannot reach any device's link.
func NewUnavailableServiceHandler() *UnavailableServiceHandler {
	return &UnavailableServiceHandler{}
}

func (h *UnavailableServiceHandler) GetDeviceLogs(_ context.Context, _ uuid.UUID, _ string, req Request) (RecordStream, domain.Status) {
	if _, status := validate(req); status.Code != http.StatusOK {
		return nil, status
	}
	return nil, domain.NewFailureStatus(http.StatusServiceUnavailable, ReasonDeviceUnreachable,
		"this server is not running the agent link dispatch layer, so no device link can be reached")
}

func (h *ServiceHandler) GetDeviceLogs(ctx context.Context, orgId uuid.UUID, name string, req Request) (RecordStream, domain.Status) {
	params, status := validate(req)
	if status.Code != http.StatusOK {
		return nil, status
	}
	// Set after validation and never from the request: the cap is the
	// deployment's, and a caller who tried to name it was refused before
	// reaching here as having sent an unknown parameter.
	params.MaxLines = h.maxLines

	// One device read, and it does two things. It separates a device that
	// does not exist from one that exists and cannot be reached -- without it
	// both would present as "no registration", and a caller probing for
	// device names could not be told apart from one diagnosing a device that
	// is offline. And it carries the agent version the capability check
	// below reads, so that check costs no second read.
	device, status := h.devices.GetDevice(ctx, orgId, name)
	if status.Code != http.StatusOK {
		return nil, status
	}

	// An agent that is readably too old is refused here rather than being
	// sent a request it would refuse itself. An agent whose version is
	// unknown is not refused at all: the request goes ahead and the outcome
	// says what is actually known about the device, which for an absent link
	// is that it is unreachable.
	if agentCapability(device) == capabilityTooOld {
		return nil, statusCapabilityUnsupported(name, device.Status.SystemInfo.AgentVersion)
	}

	logRequest, err := wire.EncodeRequest(params)
	if err != nil {
		// The parameters passed validation, so failing to encode them is this
		// service disagreeing with itself rather than anything the caller did.
		h.log.Errorf("Device logs: encoding parameters for %s: %v", name, err)
		return nil, domain.StatusInternalServerError("the log request could not be encoded")
	}

	session, err := h.dispatcher.Submit(ctx, orgId, name, &wirepb.Request{
		Trace: traceContext(ctx),
		Kind:  &wirepb.Request_Log{Log: logRequest},
	})
	if err != nil {
		return nil, h.submitStatus(ctx, name, err)
	}

	stream, status := openStream(ctx, session.Records(), session.Close, FirstMessageBudget, wire.ResponseByteCeiling)
	if status.Code != http.StatusOK {
		// Returned as an untyped nil, so that a failed retrieval is a nil
		// interface rather than an interface holding a nil pointer.
		return nil, status
	}
	return stream, status
}

// submitStatus maps a failure to start the request. Nothing was written to any
// link in any of these cases, so each is a pre-header failure.
func (h *ServiceHandler) submitStatus(ctx context.Context, name string, err error) domain.Status {
	switch {
	case ctx.Err() != nil:
		return statusCallerGone()
	case stderrors.Is(err, agentlink.ErrDeviceUnreachable):
		// No link appeared within the acceptance budget. This does not
		// separate an offline device from one that is reconnecting, and it is
		// deliberately never resolved into a verdict about what the device's
		// agent can do: absence of a registration says nothing about the
		// methods the agent implements.
		return domain.NewFailureStatus(http.StatusServiceUnavailable, ReasonDeviceUnreachable,
			fmt.Sprintf("no agent link is currently established for device %q", name))
	case stderrors.Is(err, agentlink.ErrDeviceTimeout):
		return domain.NewFailureStatus(http.StatusGatewayTimeout, ReasonDeviceTimeout,
			fmt.Sprintf("the request to device %q was not accepted within the acceptance budget", name))
	case stderrors.Is(err, agentlink.ErrOverloaded):
		return domain.NewFailureStatus(http.StatusTooManyRequests, ReasonDeviceBusy,
			fmt.Sprintf("the replica holding the link for device %q is at request capacity", name))
	case stderrors.Is(err, agentlink.ErrRetrievalFailed):
		return domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			fmt.Sprintf("the log request for device %q could not be started", name))
	default:
		h.log.Errorf("Device logs: submitting request for %s: %v", name, err)
		return domain.StatusInternalServerError("the log request could not be started")
	}
}

// Stream is the RecordStream a live retrieval produces.
type Stream struct {
	first        *Record
	records      <-chan agentlink.Record
	close        func()
	terminalSeen bool
	done         bool
	// contentBytes is what this response has carried so far, counted the way
	// the ceiling counts: decoded log text only.
	contentBytes int64
	// ceiling is wire.ResponseByteCeiling in production. It is a field so
	// the boundary can be exercised without composing a hundred mebibytes;
	// the only non-test caller passes the constant, and nothing outside this
	// package can choose another.
	ceiling int64
}

// charge adds one record's content to the response total and reports whether
// it still fits under the byte ceiling.
//
// The ceiling is enforced here as well as on the device, and the duplication
// is deliberate rather than defensive clutter: this is where the returned
// representation is actually produced, so this is the one place that can
// still be right if a device counts differently or not at all. Both ends use
// the same inclusive boundary and report the same reason, so which of them
// notices first is invisible to the caller.
//
// A record that would cross the ceiling is not delivered in part. Cutting it
// to land exactly on the boundary would be a silent byte truncation, which is
// precisely what the line cap exists to do explicitly and the ceiling exists
// to refuse.
func (s *Stream) charge(content string) bool {
	if int64(len(content)) > s.ceiling-s.contentBytes {
		return false
	}
	s.contentBytes += int64(len(content))
	return true
}

// statusResponseTooLarge is the outcome of crossing the ceiling. It is a
// failure in both of its forms -- 413 ahead of the body, the terminal record
// after it -- and never a truncation: Truncated stays unset, because a caller
// must not read the prefix already delivered as a complete shorter answer.
func statusResponseTooLarge(ceiling int64) domain.Status {
	return domain.NewFailureStatus(http.StatusRequestEntityTooLarge, ReasonResponseTooLarge,
		fmt.Sprintf("the response would carry more than the maximum of %d bytes of log text", ceiling))
}

// openStream waits for the first message and decides whether this retrieval
// has a response body at all.
//
// This is the error-timing rule: until the first message arrives nothing has
// been committed, so a failure can still be an HTTP status with a Status body.
// After it, the status is 200 and any later failure has to be reported in band.
// The two forms carry the same reason for the same cause, which is what lets a
// caller handle a failure the same way whichever side of the header it fell.
func openStream(ctx context.Context, records <-chan agentlink.Record, closeFn func(), budget time.Duration, ceiling int64) (*Stream, domain.Status) {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()

	select {
	case record, ok := <-records:
		if !ok {
			closeFn()
			return nil, statusFromLinkResult(nil)
		}
		switch record.Kind {
		case agentlink.RecordResult:
			closeFn()
			if isSuccess(record.Status) {
				// A valid source with no matching content. It is a success,
				// not an empty failure, so it is answered with one record
				// whose content is empty rather than with 204 or a 404 that
				// would be indistinguishable from a missing source.
				return &Stream{first: &Record{}, terminalSeen: true, ceiling: ceiling}, domain.StatusOK()
			}
			return nil, statusFromLinkResult(record.Status)
		default:
			first, status := contentRecord(record)
			if status.Code != http.StatusOK {
				closeFn()
				return nil, status
			}
			stream := &Stream{first: &first, records: records, close: closeFn, ceiling: ceiling}
			if !stream.charge(first.Content) {
				// Nothing has been written yet, so the ceiling is reported as
				// an HTTP status rather than in band. It takes a single
				// message larger than the ceiling to reach this, which the
				// link's own message bound makes impossible from a conforming
				// peer -- but the check belongs where the response is
				// produced, not where it is convenient.
				closeFn()
				return nil, statusResponseTooLarge(ceiling)
			}
			return stream, domain.StatusOK()
		}

	case <-deadline.C:
		closeFn()
		return nil, domain.NewFailureStatus(http.StatusGatewayTimeout, ReasonDeviceTimeout,
			fmt.Sprintf("the device did not respond within %s", budget))

	case <-ctx.Done():
		closeFn()
		return nil, statusCallerGone()
	}
}

var _ RecordStream = (*Stream)(nil)

func (s *Stream) Next(ctx context.Context) (Record, bool) {
	if s.done {
		return Record{}, false
	}
	if s.first != nil {
		record := *s.first
		s.first = nil
		s.done = s.terminalSeen
		return record, true
	}

	select {
	case record, ok := <-s.records:
		if !ok {
			s.done = true
			if s.terminalSeen {
				return Record{}, false
			}
			// The channel closed with no outcome. The dispatcher guarantees a
			// terminal record on every path, so this should not happen -- but
			// ending the body here regardless would present a truncated
			// snapshot as a complete one, which is the one thing a log reader
			// must never be told.
			return terminalRecord(statusFromLinkResult(nil)), true
		}
		if record.Kind == agentlink.RecordResult {
			s.done = true
			s.terminalSeen = true
			if isSuccess(record.Status) {
				// Success carries no terminal record: the body is the content
				// records and ends with them. A status record here would have
				// to be distinguished from a failure by its code, which is
				// exactly the ambiguity naming the reasons removes.
				return Record{}, false
			}
			return terminalRecord(statusFromLinkResult(record.Status)), true
		}
		content, status := contentRecord(record)
		if status.Code != http.StatusOK {
			s.done = true
			s.terminalSeen = true
			return terminalRecord(status), true
		}
		if !s.charge(content.Content) {
			// Past the header, so the ceiling can only be reported in band.
			// The record that would have crossed it is not delivered at all.
			s.done = true
			s.terminalSeen = true
			return terminalRecord(statusResponseTooLarge(s.ceiling)), true
		}
		return content, true

	case <-ctx.Done():
		s.done = true
		return Record{}, false
	}
}

func (s *Stream) Close() {
	if s.close != nil {
		s.close()
		s.close = nil
	}
}

// contentRecord decodes one data record's payload.
func contentRecord(record agentlink.Record) (Record, domain.Status) {
	payload, err := linkContent(record)
	if err != nil {
		// A payload that cannot be read is a protocol violation scoped to
		// this request, and a violation is never quietly upgraded into a
		// success or into a shorter result.
		return Record{}, domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			"the device sent log content that could not be decoded")
	}
	return Record{
		Content:         payload.Content,
		BacklogComplete: payload.BacklogComplete,
		Truncated:       payload.Truncated,
		Rotated:         payload.Rotated,
	}, domain.StatusOK()
}

func terminalRecord(status domain.Status) Record {
	return Record{Status: &status}
}

// linkContent reads one data record back into the log chunk the agent sent.
func linkContent(record agentlink.Record) (*wire.Payload, error) {
	resp, err := record.LinkResponse()
	if err != nil {
		return nil, err
	}
	log := resp.GetLog()
	if log == nil {
		return nil, fmt.Errorf("the record carries no log content")
	}
	return wire.DecodeResponse(log)
}

func isSuccess(status *agentlink.Status) bool {
	return status != nil && status.ResultCode() == protocol.CodeOK
}

// traceContext carries the caller's span into the envelope, so the agent
// parents its work on the request that asked for it rather than on the link
// or the handshake, which outlive every request on them.
func traceContext(ctx context.Context) *wirepb.TraceContext {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	trace := &wirepb.TraceContext{}
	if v, ok := carrier["traceparent"]; ok {
		trace.Traceparent = proto.String(v)
	}
	if v, ok := carrier["tracestate"]; ok {
		trace.Tracestate = proto.String(v)
	}
	if trace.Traceparent == nil && trace.Tracestate == nil {
		return nil
	}
	return trace
}

// statusCallerGone reports that the caller's context ended before the outcome
// was fixed.
//
// It is never rendered. The transport checks the request context before it
// writes, because writing to a connection that is already gone would at best
// be discarded and at worst be a header written after the body. It carries the
// link's Cancelled name, which for exactly this reason is not one of the
// reasons a caller can ever receive.
func statusCallerGone() domain.Status {
	return domain.NewFailureStatus(statusCodeClientClosedRequest, reasonCancelled,
		"the caller is no longer present")
}

// statusCodeClientClosedRequest is nginx's 499, which Go's net/http does not
// name. It is only ever a marker on a status that is not written.
const statusCodeClientClosedRequest = 499
