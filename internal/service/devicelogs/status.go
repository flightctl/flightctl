package devicelogs

import (
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/logsession"
)

// statusCodeClientClosedRequest marks a caller that is no longer present. It
// is never written to anyone, because there is nobody left to read it.
const statusCodeClientClosedRequest = 499

// resultStatus maps each outcome a device can report to the status a caller
// sees. The unspecified and cancelled outcomes are deliberately absent:
// neither is something a caller is ever shown.
var resultStatus = map[devicelogs.ResultCode]struct {
	code        int32
	reason      string
	description string
}{
	devicelogs.ResultRetrievalFailed: {
		http.StatusBadGateway, devicelogs.ReasonRetrievalFailed, "the device failed to retrieve the logs"},
	devicelogs.ResultSourceNotFound: {
		http.StatusNotFound, devicelogs.ReasonSourceNotFound, "the log source does not exist on the device"},
	devicelogs.ResultBootUnavailable: {
		http.StatusUnprocessableEntity, devicelogs.ReasonBootUnavailable, "the requested boot is not present in the device's journal"},
	devicelogs.ResultDeviceTimeout: {
		http.StatusGatewayTimeout, devicelogs.ReasonDeviceTimeout, "the device's own budget for assembling the response expired"},
	devicelogs.ResultResponseTooLarge: {
		http.StatusRequestEntityTooLarge, devicelogs.ReasonResponseTooLarge, "the response would exceed the maximum size"},
	devicelogs.ResultMethodNotSupported: {
		http.StatusNotImplemented, devicelogs.ReasonCapabilityUnsupported, "the device's agent does not implement log retrieval"},
	devicelogs.ResultSourceNotPermitted: {
		http.StatusBadRequest, devicelogs.ReasonSourceNotPermitted, "the log source is outside the permitted root"},
	devicelogs.ResultSourceNotRegularFile: {
		http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotRegularFile, "the log source is not a regular file"},
	devicelogs.ResultSourceNotReadable: {
		http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotReadable, "the log source exists but could not be read"},
	devicelogs.ResultSourceNotTextEncoded: {
		http.StatusUnprocessableEntity, devicelogs.ReasonSourceNotTextEncoded, "the log source is not text-encoded"},
}

// statusFromResult renders a device's terminal result. A missing result is a
// failure of its own: the service never ends a response without an outcome.
func statusFromResult(result *logsession.Result) domain.Status {
	if result == nil {
		return domain.NewFailureStatus(http.StatusBadGateway, devicelogs.ReasonRetrievalFailed,
			"the device stream ended without a result for this request")
	}
	mapped, ok := resultStatus[result.Code]
	if !ok {
		return domain.NewFailureStatus(http.StatusBadGateway, devicelogs.ReasonRetrievalFailed,
			fmt.Sprintf("the device reported an unmapped result code %q", devicelogs.Trim(result.Code.String())))
	}
	if mapped.reason == devicelogs.ReasonCapabilityUnsupported {
		// The remedy is to upgrade the agent whatever the device said about
		// it, so the service states that rather than relaying the device's
		// own wording.
		return domain.NewFailureStatus(mapped.code, mapped.reason, mapped.description)
	}
	message := result.Message
	if message == "" {
		message = mapped.description
	}
	// The agent's terminal message is diagnostic content, not an untrusted
	// field that needs the short quoting bound used by validation errors.
	return domain.NewFailureStatus(mapped.code, mapped.reason, message)
}

func statusCallerGone() domain.Status {
	return domain.NewFailureStatus(statusCodeClientClosedRequest, devicelogs.ReasonCancelled, "the caller is no longer present")
}

func statusResponseTooLarge(ceiling int64) domain.Status {
	return domain.NewFailureStatus(http.StatusRequestEntityTooLarge, devicelogs.ReasonResponseTooLarge,
		fmt.Sprintf("the response would carry more than the maximum of %d bytes of log text", ceiling))
}

func isSuccess(result *logsession.Result) bool {
	return result != nil && result.Code == devicelogs.ResultOK
}
