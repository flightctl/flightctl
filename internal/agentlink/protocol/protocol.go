// Package protocol implements the agent link wire contract: the
// flightctl.agentlink.v1 subprotocol, its protobuf envelope, and the strict
// decoder that envelope requires.
//
// The package is pure: it performs no I/O, owns no goroutines, and is shared
// verbatim by the service-side route and the agent-side link manager so both
// ends enforce one contract rather than two similar ones.
//
// One Envelope travels in one WebSocket BINARY message. A TEXT message is not
// part of this contract: an earlier preview of this subprotocol carried a JSON
// object per TEXT message, and a peer still speaking it negotiates the same
// token but cannot interoperate. The mismatch surfaces as a link-scoped
// protocol error on the first message rather than as a partially understood
// session.
package protocol

import "github.com/flightctl/flightctl/internal/agentlink/wirepb"

// Subprotocol is the WebSocket subprotocol token that selects this envelope
// family and fixes its version. Both ends verify it: the service before
// upgrading, the agent by reading Conn.Subprotocol() after a successful dial.
const Subprotocol = "flightctl.agentlink.v1"

// Version is the only envelope version valid on Subprotocol. Every message in
// both directions carries it; any other value is a link-scoped violation,
// because a receiver has no agreed way to interpret the rest of the message --
// including its request id.
const Version uint32 = 1

// Role is which endpoint a peer is. It is a local property of the process, not
// a wire member: the envelope carries no originator field, and an endpoint's
// role is established by the connection's verified identity rather than by
// anything a message asserts.
//
// Role decides which arms an endpoint answers in the responder position. It is
// never an authentication claim and never grants a permission.
type Role string

const (
	RoleService Role = "service"
	RoleAgent   Role = "agent"
)

// Opposite returns the endpoint role that is not r.
func (r Role) Opposite() Role {
	if r == RoleService {
		return RoleAgent
	}
	return RoleService
}

// Kind discriminates the three envelope bodies. There is no request/response
// pair in the JSON-RPC sense: a request is followed by zero or more
// non-terminal responses and exactly one terminal result.
type Kind string

const (
	KindRequest  Kind = "request"
	KindResponse Kind = "response"
	KindCancel   Kind = "cancel"
)

// Arm names a typed request variant. The variant replaces the method-name
// string an earlier revision carried: a request selects its operation by which
// oneof arm it sets, so an unimplemented operation is a shape this build has no
// field for rather than a string it failed to recognise.
type Arm string

const (
	// ArmLog is the log retrieval request variant.
	ArmLog Arm = "log"
	// ArmUnknown is an arm this build does not implement. It is reported for a
	// request that is otherwise well formed and carries exactly one
	// unrecognised arm, and is answered with one terminal
	// CodeMethodNotSupported.
	ArmUnknown Arm = ""
)

// Code is a request's terminal outcome.
type Code = wirepb.ResultCode

// The outcome codes this profile defines. An unrecognised code on a received
// result is a request-scoped violation reported as CodeRetrievalFailed, never
// read as success.
const (
	// CodeOK is normal completion. It is sent after any final non-terminal
	// response for the same request and leaves the link open.
	CodeOK = wirepb.ResultCode_RESULT_CODE_OK
	// CodeCancelled confirms that a cancelled request stopped its work. It is
	// cleanup accounting: the requester fixed the outcome when it cancelled and
	// does not wait for this.
	CodeCancelled = wirepb.ResultCode_RESULT_CODE_CANCELLED
	// CodeMethodNotSupported answers a well-formed request whose arm this
	// responder does not implement. It starts no work and leaves the link and
	// siblings untouched. It carries no version verdict.
	CodeMethodNotSupported = wirepb.ResultCode_RESULT_CODE_METHOD_NOT_SUPPORTED
	// CodeRetrievalFailed is the generic request-scoped failure. It covers a
	// malformed request, a request whose parameters this responder rejects,
	// and any device-side failure with no more specific code below.
	CodeRetrievalFailed = wirepb.ResultCode_RESULT_CODE_RETRIEVAL_FAILED

	// CodeSourceNotFound reports that the named source does not exist.
	CodeSourceNotFound = wirepb.ResultCode_RESULT_CODE_SOURCE_NOT_FOUND
	// CodeBootUnavailable reports that the requested boot is not present in
	// the journal. It is the ordinary outcome of the previous boot on a
	// device whose journal is volatile, not a device fault.
	CodeBootUnavailable = wirepb.ResultCode_RESULT_CODE_BOOT_UNAVAILABLE
	// CodeDeviceTimeout reports that the agent's own budget for assembling
	// the response expired before it could. It is the agent giving up, never
	// the requester's deadline reflected back.
	CodeDeviceTimeout = wirepb.ResultCode_RESULT_CODE_DEVICE_TIMEOUT
	// CodeResponseTooLarge reports that the response would exceed a fixed
	// byte ceiling. It is a stated failure rather than a silent truncation:
	// the bytes that fit are never returned as a success.
	CodeResponseTooLarge = wirepb.ResultCode_RESULT_CODE_RESPONSE_TOO_LARGE

	// CodeSourceNotPermitted reports that the named source, or a file that
	// replaced it while it was being followed, does not resolve inside a root
	// the responder may read. It is distinct from CodeSourceNotFound because
	// the two tell the requester different things: one is somewhere it may
	// not look, the other is somewhere that is not there.
	CodeSourceNotPermitted = wirepb.ResultCode_RESULT_CODE_SOURCE_NOT_PERMITTED
	// CodeSourceNotRegularFile reports a directory, FIFO, socket or device
	// node where a regular file was required.
	CodeSourceNotRegularFile = wirepb.ResultCode_RESULT_CODE_SOURCE_NOT_REGULAR_FILE
	// CodeSourceNotTextEncoded reports a source that is not text in an
	// encoding the responder decodes, or that stopped being valid text
	// partway through. No substitution character is ever returned in its
	// place, so this code is the only way the requester learns of it.
	CodeSourceNotTextEncoded = wirepb.ResultCode_RESULT_CODE_SOURCE_NOT_TEXT_ENCODED
	// CodeSourceNotReadable reports a source that exists and is permitted but
	// could not be read.
	CodeSourceNotReadable = wirepb.ResultCode_RESULT_CODE_SOURCE_NOT_READABLE
)

// IsValidCode reports whether code is one this profile defines.
//
// The zero value is excluded deliberately. proto3 cannot distinguish an absent
// scalar from one explicitly set to zero, so accepting the unspecified code
// would turn a result whose code member never arrived into a definite outcome.
func IsValidCode(code Code) bool {
	for _, defined := range definedCodes {
		if code == defined {
			return true
		}
	}
	return false
}

// definedCodes is the closed set, written out once. Deriving it from the
// generated enum would accept any value the schema happens to carry,
// including one this build has no behaviour for.
var definedCodes = []Code{
	CodeOK, CodeCancelled, CodeMethodNotSupported, CodeRetrievalFailed,
	CodeSourceNotFound, CodeBootUnavailable, CodeDeviceTimeout,
	CodeResponseTooLarge, CodeSourceNotPermitted, CodeSourceNotRegularFile,
	CodeSourceNotTextEncoded, CodeSourceNotReadable,
}

// CodeName renders a code for a log line or a diagnostic. An unrecognised code
// renders as its number so a future peer's value stays readable in an operator
// log without being treated as a known outcome.
func CodeName(code Code) string {
	if !IsValidCode(code) {
		return "UNRECOGNISED(" + itoa(int64(code)) + ")"
	}
	return code.String()
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var buf [20]byte
	i := len(buf)
	for v != 0 {
		i--
		d := v % 10
		if d < 0 {
			d = -d
		}
		buf[i] = byte('0' + d)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// DefinedCodes returns the outcome codes this profile defines, in the order
// the schema declares them. It is how a caller that has to map the set onto
// another representation stays in step with IsValidCode.
func DefinedCodes() []Code {
	return append([]Code(nil), definedCodes...)
}
