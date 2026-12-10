package devicelogs

import (
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/agentlink"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/domain"
)

// The reasons this endpoint reports. A caller distinguishes outcomes by this
// string, never by parsing the message, so each one names a distinct condition
// and no two conditions share a name.
//
// Seven of them name the same condition the link's outcome codes name -- the
// same condition means the same thing on both sides, which is what makes a
// single numeric transport status insufficient and the named reason
// necessary. Four are decided here and the agent never sends them. Two,
// DeviceTimeout and ResponseTooLarge, can be reached from either side and read
// the same either way.
const (
	// ReasonForbidden is decided here: the caller does not hold devices/logs.
	// It is produced by the authorization middleware ahead of this service.
	ReasonForbidden = "Forbidden"
	// ReasonInvalidParameters is decided here, before dispatch. It names the
	// parameter at fault in its message.
	ReasonInvalidParameters = "InvalidParameters"
	// ReasonDeviceUnreachable is decided here: no link for the device was
	// found within the acceptance budget. It does not separate an offline
	// device from one that is reconnecting, and it is never resolved into a
	// verdict about what the agent can do.
	ReasonDeviceUnreachable = "DeviceUnreachable"
	// ReasonDeviceBusy is decided here, at admission.
	ReasonDeviceBusy = "DeviceBusy"

	// ReasonSourceNotPermitted is produced on both sides: here for a path that
	// is not absolute or resolves outside the permitted root, and by the agent
	// for a post-rotation replacement that fails the same check.
	ReasonSourceNotPermitted = "SourceNotPermitted"

	// ReasonSourceNotFound is the agent's: the named source does not exist.
	ReasonSourceNotFound = "SourceNotFound"
	// ReasonSourceNotRegularFile is the agent's: a directory, FIFO or device
	// node.
	ReasonSourceNotRegularFile = "SourceNotRegularFile"
	// ReasonSourceNotReadable is the agent's: the source exists but cannot be
	// read.
	ReasonSourceNotReadable = "SourceNotReadable"
	// ReasonSourceNotTextEncoded is the agent's: the source is not text.
	ReasonSourceNotTextEncoded = "SourceNotTextEncoded"
	// ReasonBootUnavailable is the agent's: the requested boot is not in the
	// journal. It is the ordinary outcome of boot=previous where journald is
	// volatile, not a device fault.
	ReasonBootUnavailable = "BootUnavailable"
	// ReasonRetrievalFailed is the agent's device-side failure, and is also
	// what this service reports for a request whose link ended with no result
	// for it. A protocol violation is never upgraded into a success: an absent
	// or unrecognised reason arrives here.
	ReasonRetrievalFailed = "RetrievalFailed"

	// ReasonDeviceTimeout is reached from either side: the agent's own scan
	// budget, or this service's wait for the agent's first message.
	ReasonDeviceTimeout = "DeviceTimeout"
	// ReasonResponseTooLarge is reached from either side: the agent's byte
	// counter or this service's. It is a failure and never a truncation.
	ReasonResponseTooLarge = "ResponseTooLarge"

	// ReasonCapabilityUnsupported is reached two ways, and they are the same
	// answer to the caller because the remedy is the same: upgrade the
	// device's agent.
	//
	// Ahead of the request, from a reported agent version below the minimum
	// (see capability.go). And after it, as the one non-identity mapping in
	// the table below: a connected agent that answers the log arm with
	// MethodNotSupported cannot serve logs at all, which is a capability
	// verdict rather than a retrieval failure.
	//
	// Neither route is ever reached from an *unknown* version. An absence of
	// information about a device is not evidence that it is too old.
	ReasonCapabilityUnsupported = "CapabilityUnsupported"
)

// linkCodeStatus maps an agent-link outcome code onto the HTTP status and the
// reason a caller sees.
//
// The reason a caller receives is part of the public HTTP contract and is
// written out here rather than derived from the code's schema name, so a
// change to either representation cannot silently rename the other. Every
// entry but one carries the shared name the two sides already agree on. The
// exception is the unimplemented-arm code, which the agent sends to mean "I
// do not implement this" and which a caller reads as a capability verdict
// about the device.
//
// Cancelled is deliberately absent. By the time the agent confirms a cancel
// the caller's outcome is already fixed -- usually because the caller itself
// went away -- so it never names an outcome anyone is told about, and seeing
// it here means something else fixed the outcome first.
// Each entry carries a description as well as a status, because the agent's
// message is human-readable detail that it is under no obligation to send: a
// code that arrived without one would otherwise reach a caller as a failure
// that says nothing.
var linkCodeStatus = map[protocol.Code]struct {
	code        int32
	reason      string
	description string
}{
	protocol.CodeRetrievalFailed:  {http.StatusBadGateway, ReasonRetrievalFailed, "the device failed to retrieve the logs"},
	protocol.CodeSourceNotFound:   {http.StatusNotFound, ReasonSourceNotFound, "the log source does not exist on the device"},
	protocol.CodeBootUnavailable:  {http.StatusUnprocessableEntity, ReasonBootUnavailable, "the requested boot is not present in the device's journal"},
	protocol.CodeDeviceTimeout:    {http.StatusGatewayTimeout, ReasonDeviceTimeout, "the device's own budget for assembling the response expired"},
	protocol.CodeResponseTooLarge: {http.StatusRequestEntityTooLarge, ReasonResponseTooLarge, "the response would exceed the maximum size"},
	protocol.CodeMethodNotSupported: {http.StatusNotImplemented, ReasonCapabilityUnsupported,
		"the device's agent does not implement log retrieval"},

	// The file-source codes. They complete the table of the link profile so
	// that the file source, when it is implemented, needs no change here. No
	// responder sends them today, but the schema defines them, so one
	// arriving is mapped rather than rejected.
	protocol.CodeSourceNotPermitted:   {http.StatusBadRequest, ReasonSourceNotPermitted, "the log source is outside the permitted root"},
	protocol.CodeSourceNotRegularFile: {http.StatusUnprocessableEntity, ReasonSourceNotRegularFile, "the log source is not a regular file"},
	protocol.CodeSourceNotReadable:    {http.StatusUnprocessableEntity, ReasonSourceNotReadable, "the log source exists but could not be read"},
	protocol.CodeSourceNotTextEncoded: {http.StatusUnprocessableEntity, ReasonSourceNotTextEncoded, "the log source is not text-encoded"},
}

// statusFromLinkResult converts one terminal result into the failure a caller
// is told about. It must not be called for a successful result.
func statusFromLinkResult(status *agentlink.Status) domain.Status {
	if status == nil {
		// A link that ended with no result for this request. The retrieval
		// neither succeeded nor reported why it did not, and a caller that was
		// told nothing cannot tell a complete snapshot from a truncated one.
		return domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			"the device link ended without a result for this request")
	}

	mapped, known := linkCodeStatus[status.ResultCode()]
	if !known {
		// An unrecognised or absent code, or Cancelled arriving where an
		// outcome was expected. Reported rather than guessed at: an outcome
		// is a contract, and a new one has to be mapped deliberately.
		return domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			fmt.Sprintf("the device reported an unmapped result code %q", trim(status.Code)))
	}

	if mapped.reason == ReasonCapabilityUnsupported {
		// The one non-identity mapping. "I do not implement this" is a
		// verdict about what the device can do, not about this retrieval, so
		// the agent's own wording is replaced rather than passed through.
		return domain.NewFailureStatus(mapped.code, mapped.reason, mapped.description)
	}

	message := status.Message
	if message == "" {
		message = mapped.description
	}
	return domain.NewFailureStatus(mapped.code, mapped.reason, message)
}

// trim bounds device-supplied text placed in a message, so a diagnostic never
// echoes an unbounded string back to a caller.
func trim(s string) string {
	const max = 128
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// reasonCancelled marks a status that is never rendered: the caller is gone
// before the outcome was fixed, so nothing is written to it. It deliberately
// does not appear in the reasons a caller can receive.
const reasonCancelled = "Cancelled"
