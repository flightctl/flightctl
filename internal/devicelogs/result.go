package devicelogs

// ResultCode names the outcome a device reports for one log retrieval. It is
// transport-neutral so the control plane can decide what a caller is told
// without depending on how the device said it.
type ResultCode string

const (
	// ResultUnspecified is the zero value. A device that reports it has said
	// nothing, which is itself a failure.
	ResultUnspecified ResultCode = ""
	// ResultOK reports a complete retrieval. Reaching the line cap is still OK.
	ResultOK ResultCode = "OK"
	// ResultCancelled reports a retrieval the caller abandoned. It is never
	// rendered, because there is nobody left to read it.
	ResultCancelled ResultCode = "Cancelled"
	// ResultMethodNotSupported reports an agent that does not implement log
	// retrieval.
	ResultMethodNotSupported ResultCode = "MethodNotSupported"
	// ResultRetrievalFailed reports a device-side failure with no narrower cause.
	ResultRetrievalFailed ResultCode = "RetrievalFailed"
	// ResultSourceNotFound reports a log source that does not exist.
	ResultSourceNotFound ResultCode = "SourceNotFound"
	// ResultBootUnavailable reports a boot the journal does not hold.
	ResultBootUnavailable ResultCode = "BootUnavailable"
	// ResultDeviceTimeout reports a device budget that expired before the page
	// was assembled.
	ResultDeviceTimeout ResultCode = "DeviceTimeout"
	// ResultResponseTooLarge reports a response that would exceed the maximum size.
	ResultResponseTooLarge ResultCode = "ResponseTooLarge"
	// ResultSourceNotPermitted reports a log source outside the permitted root.
	ResultSourceNotPermitted ResultCode = "SourceNotPermitted"
	// ResultSourceNotRegularFile reports a log source that is not a regular file.
	ResultSourceNotRegularFile ResultCode = "SourceNotRegularFile"
	// ResultSourceNotTextEncoded reports a log source that is not text.
	ResultSourceNotTextEncoded ResultCode = "SourceNotTextEncoded"
	// ResultSourceNotReadable reports a log source that exists but could not be read.
	ResultSourceNotReadable ResultCode = "SourceNotReadable"
)

// resultCodes lists every outcome a device may report, so a new one has to be
// added here deliberately rather than arriving as an unrecognised string.
var resultCodes = []ResultCode{
	ResultOK,
	ResultCancelled,
	ResultMethodNotSupported,
	ResultRetrievalFailed,
	ResultSourceNotFound,
	ResultBootUnavailable,
	ResultDeviceTimeout,
	ResultResponseTooLarge,
	ResultSourceNotPermitted,
	ResultSourceNotRegularFile,
	ResultSourceNotTextEncoded,
	ResultSourceNotReadable,
}

// ResultCodes returns every outcome a device may report.
func ResultCodes() []ResultCode {
	out := make([]ResultCode, len(resultCodes))
	copy(out, resultCodes)
	return out
}

// Known reports whether c is an outcome this release understands.
func (c ResultCode) Known() bool {
	for _, known := range resultCodes {
		if known == c {
			return true
		}
	}
	return false
}

func (c ResultCode) String() string { return string(c) }
