package protocol

import (
	"fmt"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"google.golang.org/protobuf/proto"
)

// Messages this endpoint composes are built through the constructors below
// rather than by assembling an envelope in place, so every outgoing message
// carries the version, a bounded request id, and exactly one body arm.

func marshal(env *wirepb.Envelope) ([]byte, error) {
	msg, err := proto.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("encoding envelope for %s: %w", env.GetRequestId(), err)
	}
	if err := ValidateComposed(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// checkID rejects an identifier this endpoint must not put on the wire.
//
// proto.Marshal rejects invalid UTF-8 in a string field, but it reports it as
// a marshalling failure after the message has been built. Checking here keeps
// the rejection where the caller can still act on it -- before the request is
// registered or enqueued -- and keeps the diagnostic about the identifier
// rather than about the encoder.
func checkID(id string) error {
	if id == "" || len(id) > MaxIDLen {
		return fmt.Errorf("request id must be non-empty and at most %d bytes", MaxIDLen)
	}
	if !utf8.ValidString(id) {
		return fmt.Errorf("request id is not valid UTF-8")
	}
	return nil
}

// EncodeRequest builds a request message. req must carry exactly one arm; an
// endpoint that cannot name an operation has nothing to ask for.
func EncodeRequest(id string, req *wirepb.Request) ([]byte, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if req == nil || req.GetKind() == nil {
		return nil, fmt.Errorf("request %s selects no operation", id)
	}
	return marshal(&wirepb.Envelope{
		Version:   Version,
		RequestId: id,
		Body:      &wirepb.Envelope_Request{Request: req},
	})
}

// EncodeResponse builds one non-terminal response carrying a chunk of a
// request's output.
//
// A terminal result is refused here: result and content are distinct arms, so
// a failing outcome can never arrive fused to payload bytes, and routing every
// outcome through EncodeResult keeps the one-result-each rule in one place.
func EncodeResponse(id string, resp *wirepb.Response) ([]byte, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if resp == nil || resp.GetKind() == nil {
		return nil, fmt.Errorf("response %s carries no content", id)
	}
	if resp.GetResult() != nil {
		return nil, fmt.Errorf("response %s carries a terminal result", id)
	}
	return marshal(&wirepb.Envelope{
		Version:   Version,
		RequestId: id,
		Body:      &wirepb.Envelope_Response{Response: resp},
	})
}

// EncodeResult builds the terminal result for one request.
//
// The message is truncated to its bound here rather than by the caller, so a
// diagnostic naming rejected input can never grow an outgoing message past the
// composing bound.
func EncodeResult(id string, code Code, message string) ([]byte, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if !IsValidCode(code) {
		return nil, fmt.Errorf("refusing to send unrecognised result code %s", CodeName(code))
	}
	return marshal(&wirepb.Envelope{
		Version:   Version,
		RequestId: id,
		Body: &wirepb.Envelope_Response{Response: &wirepb.Response{
			Kind: &wirepb.Response_Result{Result: &wirepb.Result{
				Code:    code,
				Message: truncate(message, MaxStatusMessageLen),
			}},
		}},
	})
}

// EncodeCancel builds a cancel for one request. Cancellation is per request
// and never touches the link: a cancel must not close the connection and must
// not disturb any sibling.
func EncodeCancel(id, reason, message string) ([]byte, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	return marshal(&wirepb.Envelope{
		Version:   Version,
		RequestId: id,
		Body: &wirepb.Envelope_Cancel{Cancel: &wirepb.Cancel{
			Reason:  truncate(reason, MaxReasonLen),
			Message: truncate(message, MaxStatusMessageLen),
		}},
	})
}
