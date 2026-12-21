package devicelogs

import (
	"net/http"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
)

type capability int

const (
	// capabilityUnknown means the device has not reported any status. The
	// request proceeds and whatever actually happens is reported.
	capabilityUnknown capability = iota
	capabilitySupported
	capabilityUnsupported
)

// agentCapability requires the agent to advertise log support explicitly.
// Omission is not support: agents that predate the capability omit the field.
func agentCapability(device *domain.Device) capability {
	if device == nil || device.Status == nil {
		return capabilityUnknown
	}
	if supported := device.Status.SystemInfo.DeviceLogsSupported; supported != nil && *supported {
		return capabilitySupported
	}
	return capabilityUnsupported
}

func statusCapabilityUnsupported(name string) domain.Status {
	return domain.NewFailureStatus(http.StatusNotImplemented, devicelogs.ReasonCapabilityUnsupported,
		"device "+name+" has not reported support for device log retrieval; "+
			"upgrade the agent to a version that supports it")
}
