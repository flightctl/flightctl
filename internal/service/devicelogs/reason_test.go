package devicelogs

import (
	"net/http"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/stretchr/testify/assert"
)

func TestStatusFromLinkResult(t *testing.T) {
	tests := []struct {
		name   string
		status *protocol.Status
		code   int32
		reason string
	}{
		{
			name:   "When the agent reports a device-side failure it should be 502 RetrievalFailed",
			status: &protocol.Status{Reason: protocol.ReasonRetrievalFailed, Message: "journalctl exited with signal 9"},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the agent reports a missing source it should be 404 SourceNotFound",
			status: &protocol.Status{Reason: protocol.ReasonSourceNotFound},
			code:   http.StatusNotFound,
			reason: ReasonSourceNotFound,
		},
		{
			name:   "When the agent reports an absent boot it should be 422 BootUnavailable",
			status: &protocol.Status{Reason: protocol.ReasonBootUnavailable},
			code:   http.StatusUnprocessableEntity,
			reason: ReasonBootUnavailable,
		},
		{
			name:   "When the agent reports its own scan budget expiring it should be 504 DeviceTimeout",
			status: &protocol.Status{Reason: protocol.ReasonDeviceTimeout},
			code:   http.StatusGatewayTimeout,
			reason: ReasonDeviceTimeout,
		},
		{
			name:   "When the agent reports the byte ceiling it should be 413 ResponseTooLarge",
			status: &protocol.Status{Reason: protocol.ReasonResponseTooLarge},
			code:   http.StatusRequestEntityTooLarge,
			reason: ReasonResponseTooLarge,
		},
		{
			name:   "When a connected agent does not implement the method it should be 501 CapabilityUnsupported",
			status: &protocol.Status{Reason: protocol.ReasonMethodNotSupported},
			code:   http.StatusNotImplemented,
			reason: ReasonCapabilityUnsupported,
		},
		{
			name:   "When the agent reports a path outside the permitted root it should be 400 SourceNotPermitted",
			status: &protocol.Status{Reason: ReasonSourceNotPermitted},
			code:   http.StatusBadRequest,
			reason: ReasonSourceNotPermitted,
		},
		{
			name:   "When the agent reports a source that is not a regular file it should be 422 SourceNotRegularFile",
			status: &protocol.Status{Reason: ReasonSourceNotRegularFile},
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotRegularFile,
		},
		{
			name:   "When the agent reports an unreadable source it should be 422 SourceNotReadable",
			status: &protocol.Status{Reason: ReasonSourceNotReadable},
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotReadable,
		},
		{
			name:   "When the agent reports a source that is not text it should be 422 SourceNotTextEncoded",
			status: &protocol.Status{Reason: ReasonSourceNotTextEncoded},
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotTextEncoded,
		},
		{
			name:   "When the result carries no reason it should be 502 RetrievalFailed rather than a success",
			status: &protocol.Status{},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the result carries a reason this service does not map it should be 502 RetrievalFailed",
			status: &protocol.Status{Reason: "SomethingNewerThanThisBuild"},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name: "When a cancel confirmation arrives where an outcome was expected it should be 502 RetrievalFailed",
			// Cancelled is never a reason a caller receives: by the time the
			// agent confirms one, the outcome was already fixed elsewhere.
			status: &protocol.Status{Reason: protocol.ReasonCancelled},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the link ended with no result at all it should be 502 RetrievalFailed",
			status: nil,
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := statusFromLinkResult(tt.status)
			assert.Equal(t, tt.code, got.Code)
			assert.Equal(t, tt.reason, got.Reason)
			assert.Equal(t, "Failure", got.Status)
			assert.NotEmpty(t, got.Message, "a failure a caller is shown must say something")
		})
	}
}

func TestStatusFromLinkResultIdentity(t *testing.T) {
	t.Run("When a reason is shared with the agent it should map as a string identity", func(t *testing.T) {
		// The mapping is one-to-one and, for every shared name, the identity.
		// A rename on either side would otherwise surface as a reason a caller
		// cannot match against the documented table.
		for _, reason := range []string{
			protocol.ReasonRetrievalFailed,
			protocol.ReasonSourceNotFound,
			protocol.ReasonBootUnavailable,
			protocol.ReasonDeviceTimeout,
			protocol.ReasonResponseTooLarge,
			ReasonSourceNotPermitted,
			ReasonSourceNotRegularFile,
			ReasonSourceNotReadable,
			ReasonSourceNotTextEncoded,
		} {
			assert.Equal(t, reason, statusFromLinkResult(&protocol.Status{Reason: reason, Message: "x"}).Reason)
		}
	})

	t.Run("When MethodNotSupported arrives it should be the one name that changes", func(t *testing.T) {
		got := statusFromLinkResult(&protocol.Status{Reason: protocol.ReasonMethodNotSupported})
		assert.NotEqual(t, protocol.ReasonMethodNotSupported, got.Reason)
		assert.Equal(t, ReasonCapabilityUnsupported, got.Reason)
	})

	t.Run("When a device message is unbounded it should be trimmed before it reaches a caller", func(t *testing.T) {
		long := strings.Repeat("x", 4096)
		got := statusFromLinkResult(&protocol.Status{Reason: "Unmapped" + long})
		assert.Less(t, len(got.Message), 512)
	})
}
