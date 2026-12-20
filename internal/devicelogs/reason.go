package devicelogs

// The reason vocabulary of the device log API. A reason is part of the public
// contract: the HTTP status alone is not enough to tell the cases apart, since
// an absent device and an absent log source share a code, and four distinct
// source verdicts share another.
const (
	// ReasonForbidden reports that the caller may not read this device's logs.
	ReasonForbidden = "Forbidden"
	// ReasonInvalidParameters reports a request that was refused before it
	// reached a device.
	ReasonInvalidParameters = "InvalidParameters"
	// ReasonDeviceUnreachable reports that the device never answered.
	ReasonDeviceUnreachable = "DeviceUnreachable"
	// ReasonDeviceBusy reports that the device is already serving as many log
	// retrievals as it is allowed.
	ReasonDeviceBusy = "DeviceBusy"
	// ReasonSourceNotPermitted reports a log source outside the permitted root.
	ReasonSourceNotPermitted = "SourceNotPermitted"
	// ReasonSourceNotFound reports a log source that does not exist.
	ReasonSourceNotFound = "SourceNotFound"
	// ReasonSourceNotRegularFile reports a log source that is not a regular file.
	ReasonSourceNotRegularFile = "SourceNotRegularFile"
	// ReasonSourceNotReadable reports a log source that exists but could not be read.
	ReasonSourceNotReadable = "SourceNotReadable"
	// ReasonSourceNotTextEncoded reports a log source that is not text.
	ReasonSourceNotTextEncoded = "SourceNotTextEncoded"
	// ReasonBootUnavailable reports a boot the device's journal does not hold.
	ReasonBootUnavailable = "BootUnavailable"
	// ReasonRetrievalFailed reports a device-side failure with no narrower cause.
	ReasonRetrievalFailed = "RetrievalFailed"
	// ReasonDeviceTimeout reports that a budget for assembling the response expired.
	ReasonDeviceTimeout = "DeviceTimeout"
	// ReasonResponseTooLarge reports a response that would exceed the maximum size.
	ReasonResponseTooLarge = "ResponseTooLarge"
	// ReasonCapabilityUnsupported reports an agent that does not implement log retrieval.
	ReasonCapabilityUnsupported = "CapabilityUnsupported"
)

// ReasonCancelled marks a caller who is no longer present. It is never
// rendered to anyone, because there is nobody left to read it.
const ReasonCancelled = "Cancelled"
