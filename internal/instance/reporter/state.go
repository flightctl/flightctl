package reporter

import (
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
)

const minimumDisconnectedAfter = 2 * time.Minute

func DeriveConnectionState(state *model.InstanceExportState, now time.Time) domain.ParentConnectionState {
	if state == nil || !state.Configured {
		return domain.ParentConnectionStateNotConfigured
	}

	switch state.State {
	case domain.ParentConnectionStatePending,
		domain.ParentConnectionStateRejected,
		domain.ParentConnectionStateDisconnected:
		return state.State
	case domain.ParentConnectionStateConnected, "":
		// A connected state can age out when the reporter stops. An empty state
		// is treated as approved but not yet connected.
	default:
		return state.State
	}

	if state.LastReportTime == nil {
		return domain.ParentConnectionStateDisconnected
	}
	threshold := 3 * time.Duration(state.ReportIntervalSeconds) * time.Second
	if threshold < minimumDisconnectedAfter {
		threshold = minimumDisconnectedAfter
	}
	if now.Sub(*state.LastReportTime) > threshold {
		return domain.ParentConnectionStateDisconnected
	}
	return domain.ParentConnectionStateConnected
}
