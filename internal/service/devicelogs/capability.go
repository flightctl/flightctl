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

// agentCapability requires an agent that has reported to advertise log
// support explicitly. Omission is not support: agents that predate the
// capability omit the field. A device that has never reported at all has no
// verdict yet, so the request proceeds and whatever happens is reported.
func agentCapability(device *domain.Device) capability {
	if device == nil || device.Status == nil {
		return capabilityUnknown
	}
	if supported := device.Status.SystemInfo.DeviceLogsSupported; supported != nil {
		if *supported {
			return capabilitySupported
		}
		return capabilityUnsupported
	}
	if device.Status.SystemInfo.AgentVersion == "" {
		return capabilityUnknown
	}
	return capabilityUnsupported
}

func statusCapabilityUnsupported(name string) domain.Status {
	return domain.NewFailureStatus(http.StatusNotImplemented, devicelogs.ReasonCapabilityUnsupported,
		"device "+name+" has not reported support for device log retrieval; "+
			"upgrade the agent to a version that supports it")
}
