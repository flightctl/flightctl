package devicelogs

import (
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/domain"
)

// The reasons this endpoint reports. A caller distinguishes outcomes by this
// string, never by parsing the message, so each one names a distinct condition
// and no two conditions share a name.
//
// Seven of them are the agent's own reasons carried through as a string
// identity -- the same name means the same thing on both sides, which is what
// makes a single numeric transport code insufficient and the named reason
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
	// the table below: a connected agent that answers device.logs.get with
	// MethodNotSupported cannot serve logs at all, which is a capability
	// verdict rather than a retrieval failure.
	//
	// Neither route is ever reached from an *unknown* version. An absence of
	// information about a device is not evidence that it is too old.
	ReasonCapabilityUnsupported = "CapabilityUnsupported"
)

// linkReasonStatus maps an agent-link result reason onto the HTTP status and
// reason a caller sees.
//
// Every shared name maps as a string identity. The one exception is
// MethodNotSupported, which the agent sends to mean "I do not implement this
// method" and which a caller reads as a capability verdict about the device.
//
// Cancelled is deliberately absent. By the time the agent confirms a cancel
// the caller's outcome is already fixed -- usually because the caller itself
// went away -- so it never names an outcome anyone is told about, and seeing
// it here means something else fixed the outcome first.
// Each entry carries a description as well as a code, because the agent's
// message is human-readable detail that it is under no obligation to send: a
// reason that arrived without one would otherwise reach a caller as a failure
// that says nothing.
var linkReasonStatus = map[string]struct {
	code        int32
	description string
}{
	protocol.ReasonRetrievalFailed:    {http.StatusBadGateway, "the device failed to retrieve the logs"},
	protocol.ReasonSourceNotFound:     {http.StatusNotFound, "the log source does not exist on the device"},
	protocol.ReasonBootUnavailable:    {http.StatusUnprocessableEntity, "the requested boot is not present in the device's journal"},
	protocol.ReasonDeviceTimeout:      {http.StatusGatewayTimeout, "the device's own budget for assembling the response expired"},
	protocol.ReasonResponseTooLarge:   {http.StatusRequestEntityTooLarge, "the response would exceed the maximum size"},
	protocol.ReasonMethodNotSupported: {http.StatusNotImplemented, "the device's agent does not implement log retrieval"},

	// The file-source reasons. They complete the table of the link profile so
	// that the file source, when it is implemented, needs no change here --
	// but no responder sends them today and protocol.IsValidReason does not
	// yet admit them, so a result carrying one is currently rejected by the
	// envelope decoder and arrives below as RetrievalFailed.
	ReasonSourceNotPermitted:   {http.StatusBadRequest, "the log source is outside the permitted root"},
	ReasonSourceNotRegularFile: {http.StatusUnprocessableEntity, "the log source is not a regular file"},
	ReasonSourceNotReadable:    {http.StatusUnprocessableEntity, "the log source exists but could not be read"},
	ReasonSourceNotTextEncoded: {http.StatusUnprocessableEntity, "the log source is not text-encoded"},
}

// statusFromLinkResult converts one terminal result into the failure a caller
// is told about. It must not be called for a successful result.
func statusFromLinkResult(status *protocol.Status) domain.Status {
	if status == nil {
		// A link that ended with no result for this request. The retrieval
		// neither succeeded nor reported why it did not, and a caller that was
		// told nothing cannot tell a complete snapshot from a truncated one.
		return domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			"the device link ended without a result for this request")
	}

	reason := status.Reason

	mapped, known := linkReasonStatus[reason]
	if !known {
		// An unrecognised or absent reason, or Cancelled arriving where an
		// outcome was expected. Reported rather than guessed at: a reason is
		// a contract, and a new one has to be mapped deliberately.
		return domain.NewFailureStatus(http.StatusBadGateway, ReasonRetrievalFailed,
			fmt.Sprintf("the device reported an unmapped result reason %q", trim(reason)))
	}

	message := status.Message
	if message == "" {
		message = mapped.description
	}
	if reason == protocol.ReasonMethodNotSupported {
		// The one non-identity mapping. "I do not implement this method" is a
		// verdict about what the device can do, not about this retrieval, so
		// the agent's own wording is replaced rather than passed through.
		return domain.NewFailureStatus(mapped.code, ReasonCapabilityUnsupported, mapped.description)
	}
	return domain.NewFailureStatus(mapped.code, reason, message)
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
