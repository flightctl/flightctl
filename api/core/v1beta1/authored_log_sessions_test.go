package v1beta1

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Log sessions are published by the control plane into the rendered device
// spec and read from there by the agent. Nothing authors them, so a spec that
// arrives carrying the field is rejected rather than quietly stored: an
// authored collection would persist in desired state, outliving the expiry the
// control plane tracks for the sessions it publishes itself. An empty
// collection is rejected on the same grounds, because it persists just as a
// populated one does. Omitting the field stays the ordinary case.
func TestAuthoredLogSessions(t *testing.T) {
	tests := []struct {
		name        string
		logSessions *[]DeviceLogSession
		wantErr     bool
	}{
		{
			name:        "When the field is omitted it should be accepted",
			logSessions: nil,
		},
		{
			name:        "When the collection is present but empty it should be rejected",
			logSessions: &[]DeviceLogSession{},
			wantErr:     true,
		},
		{
			name:        "When a session is authored it should be rejected",
			logSessions: &[]DeviceLogSession{{SessionID: "session-a", ExpiresAt: time.Now().Add(time.Hour)}},
			wantErr:     true,
		},
	}

	for _, fleetTemplate := range []bool{false, true} {
		scope := "On a device spec"
		if fleetTemplate {
			scope = "On a fleet template spec"
		}
		t.Run(scope, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					spec := DeviceSpec{LogSessions: tt.logSessions}
					err := errors.Join(spec.Validate(fleetTemplate)...)
					if !tt.wantErr {
						require.NoError(t, err)
						return
					}
					require.ErrorContains(t, err, "spec.logSessions")
				})
			}
		})
	}
}
