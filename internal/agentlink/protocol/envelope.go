package protocol

import (
	"strings"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

// Envelope is one decoded message.
//
// It is a thin reading of the generated message: the arm the sender chose is
// resolved once, here, so no consumer has to re-derive it and no consumer can
// reach a body the envelope did not actually carry.
type Envelope struct {
	// RequestID correlates every message belonging to one logical request.
	// Both peers share a single identifier namespace per connection.
	RequestID string
	Kind      Kind

	Request  *wirepb.Request
	Response *wirepb.Response
	Cancel   *wirepb.Cancel

	// Arm is the request variant the sender chose. It is ArmUnknown for a
	// request naming a variant this build does not implement.
	Arm Arm

	// FutureArm reports a message that is well formed but names a variant this
	// build does not implement. A request carrying one is answered with a
	// single terminal CodeMethodNotSupported; a response carrying one fails
	// only the request it names.
	FutureArm bool
}

// IsTerminal reports whether this envelope fixes its request's outcome.
// backlog_complete on a log response is a position in the stream, not an
// outcome, so a response carrying it is not terminal.
func (e *Envelope) IsTerminal() bool {
	return e.Kind == KindResponse && e.Response.GetResult() != nil
}

// Result returns the terminal result, or nil when this envelope is not one.
func (e *Envelope) Result() *wirepb.Result { return e.Response.GetResult() }

// LogChunk returns the non-terminal log response, or nil when this envelope is
// not one.
func (e *Envelope) LogChunk() *wirepb.LogResponse { return e.Response.GetLog() }

// Decode parses and validates one reassembled BINARY message.
//
// The order is fixed and is itself part of the contract. The message is
// size-checked before the decode; the version and request id are read before
// anything else, because until they are known the message cannot be attributed
// and every fault is necessarily link-scoped; and the request's arm is
// resolved before its body is inspected, so an unimplemented arm can be
// refused without validating a shape this endpoint does not know.
//
// The returned error is always either *LinkViolation or *RequestViolation.
func Decode(msg []byte) (*Envelope, error) {
	if int64(len(msg)) > MaxMessageBytes {
		return nil, linkFault(websocket.CloseMessageTooBig, "message too large",
			"message of %d bytes exceeds the %d byte limit", len(msg), MaxMessageBytes)
	}

	// proto.Unmarshal rejects a proto3 string field whose bytes are not valid
	// UTF-8, so no separate encoding check is needed: an identifier or a
	// diagnostic that is not text never reaches attribution.
	var pb wirepb.Envelope
	if err := proto.Unmarshal(msg, &pb); err != nil {
		return nil, protocolFault("message is not a valid envelope: %v", err)
	}

	if pb.GetVersion() != Version {
		// The accepted set on this link is {1}. The receiver has no agreed way
		// to interpret the rest of the message, including its request id, so it
		// must not attribute it, reply to it or downgrade silently.
		return nil, protocolFault("envelope version %d is not %d", pb.GetVersion(), Version)
	}

	id := pb.GetRequestId()
	if id == "" {
		return nil, protocolFault("envelope carries no request id")
	}
	if len(id) > MaxIDLen {
		// Rejected on the length bound before any reply is composed, so an
		// oversized id can never force an oversized response. Because the
		// over-long member is the id, the message is unattributable.
		return nil, protocolFault("request id exceeds %d bytes", MaxIDLen)
	}

	env := &Envelope{RequestID: id}

	// The structural scan runs on the encoded bytes because the facts it
	// reports -- how many arms a oneof carried, and which numbers were
	// present -- are exactly the ones the decode above has already resolved
	// away.
	report := inspectEnvelope(msg)
	if !report.ok() {
		detail := report.conflict
		if detail == "" {
			detail = report.malformed
		}
		if report.unattributable() {
			return nil, protocolFault("%s", detail)
		}
		// The body arm is still readable, so the message can be charged to its
		// request even though its contents cannot be trusted.
		env.Kind = kindOfBody(&pb)
		return nil, requestFault(env, "%s", detail)
	}
	if report.bodyArms == 0 {
		// Without a body there is no kind, so there is no way to decide
		// whether this message should be answered or dropped.
		return nil, protocolFault("envelope carries no body")
	}

	switch body := pb.GetBody().(type) {
	case *wirepb.Envelope_Request:
		env.Kind = KindRequest
		env.Request = body.Request
		return env, decodeRequest(env, report)
	case *wirepb.Envelope_Response:
		env.Kind = KindResponse
		env.Response = body.Response
		return env, decodeResponse(env, report)
	case *wirepb.Envelope_Cancel:
		env.Kind = KindCancel
		env.Cancel = body.Cancel
		return env, decodeCancel(env)
	default:
		// The scan counted a body arm, so an unset body here would mean the
		// arm number is one the generated type does not know. That is a
		// schema-versus-scan disagreement, not peer input.
		return nil, protocolFault("envelope body is not a known arm")
	}
}

// kindOfBody reads the body arm for attribution only. It is used on the fault
// path, where the body's contents are already known to be untrustworthy but
// the choice of arm still decides whether a reply is owed.
func kindOfBody(pb *wirepb.Envelope) Kind {
	switch pb.GetBody().(type) {
	case *wirepb.Envelope_Request:
		return KindRequest
	case *wirepb.Envelope_Response:
		return KindResponse
	case *wirepb.Envelope_Cancel:
		return KindCancel
	default:
		return ""
	}
}

func decodeRequest(env *Envelope, report *wireReport) error {
	if report.futureRequestArm {
		// Well formed, and naming exactly one operation this build does not
		// implement. It is refused with one terminal result rather than
		// treated as malformed, so a newer peer learns the operation is
		// missing rather than that its message was broken.
		env.Arm = ArmUnknown
		env.FutureArm = true
		return nil
	}

	if err := checkTrace(env); err != nil {
		return err
	}

	switch env.Request.GetKind().(type) {
	case *wirepb.Request_Log:
		env.Arm = ArmLog
		return nil
	default:
		// proto3 gives an absent oneof no default, and this profile assigns
		// none: a request that selects no operation is malformed, never a
		// silent no-op.
		return requestFault(env, "request selects no operation")
	}
}

func checkTrace(env *Envelope) error {
	trace := env.Request.GetTrace()
	if trace == nil {
		return nil
	}
	if n := len(trace.GetTraceparent()); n > MaxTraceMemberLen {
		return requestFault(env, "trace member %q exceeds %d bytes", "traceparent", MaxTraceMemberLen)
	}
	if n := len(trace.GetTracestate()); n > MaxTraceMemberLen {
		return requestFault(env, "trace member %q exceeds %d bytes", "tracestate", MaxTraceMemberLen)
	}
	return nil
}

func decodeResponse(env *Envelope, report *wireReport) error {
	if report.futureResponseArm {
		// A response this build cannot read fails the one request it names.
		// Nothing is sent back, so there is no exchange two peers could loop on.
		env.FutureArm = true
		return nil
	}

	switch kind := env.Response.GetKind().(type) {
	case *wirepb.Response_Result:
		result := kind.Result
		if !IsValidCode(result.GetCode()) {
			return requestFault(env, "result carries unrecognised code %s", CodeName(result.GetCode()))
		}
		if n := len(result.GetMessage()); n > MaxStatusMessageLen {
			return requestFault(env, "result message exceeds %d bytes", MaxStatusMessageLen)
		}
		return nil
	case *wirepb.Response_Log:
		return nil
	default:
		return requestFault(env, "response carries no outcome or content")
	}
}

func decodeCancel(env *Envelope) error {
	if n := len(env.Cancel.GetReason()); n > MaxReasonLen {
		return requestFault(env, "cancel reason exceeds %d bytes", MaxReasonLen)
	}
	if n := len(env.Cancel.GetMessage()); n > MaxStatusMessageLen {
		return requestFault(env, "cancel message exceeds %d bytes", MaxStatusMessageLen)
	}
	return nil
}

// truncate bounds a string before it is placed in a diagnostic, so a responder
// never echoes unbounded input back to its peer. It cuts on a rune boundary so
// the result stays a sequence of Unicode scalar values.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ValidateComposed checks a message this endpoint built against the composing
// bound, so an oversized message is caught before the write rather than by the
// peer's link-fatal read limit.
func ValidateComposed(msg []byte) error {
	if len(msg) > MaxComposedMessageBytes {
		return linkFault(websocket.CloseInternalServerErr, "internal error",
			"composed message of %d bytes exceeds the %d byte composing bound",
			len(msg), MaxComposedMessageBytes)
	}
	return nil
}

// CloseText bounds a close-frame reason to the 123 bytes a close frame can
// carry beyond its two status bytes.
func CloseText(s string) string {
	const maxCloseText = 123
	return truncate(strings.TrimSpace(s), maxCloseText)
}
