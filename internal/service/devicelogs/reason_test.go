package devicelogs

import (
	"net/http"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/stretchr/testify/assert"
)

func TestStatusFromLinkResult(t *testing.T) {
	tests := []struct {
		name   string
		status *agentlink.Status
		code   int32
		reason string
	}{
		{
			name:   "When the agent reports a device-side failure it should be 502 RetrievalFailed",
			status: agentlink.NewStatus(protocol.CodeRetrievalFailed, "journalctl exited with signal 9"),
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the agent reports a missing source it should be 404 SourceNotFound",
			status: agentlink.NewStatus(protocol.CodeSourceNotFound, ""),
			code:   http.StatusNotFound,
			reason: ReasonSourceNotFound,
		},
		{
			name:   "When the agent reports an absent boot it should be 422 BootUnavailable",
			status: agentlink.NewStatus(protocol.CodeBootUnavailable, ""),
			code:   http.StatusUnprocessableEntity,
			reason: ReasonBootUnavailable,
		},
		{
			name:   "When the agent reports its own scan budget expiring it should be 504 DeviceTimeout",
			status: agentlink.NewStatus(protocol.CodeDeviceTimeout, ""),
			code:   http.StatusGatewayTimeout,
			reason: ReasonDeviceTimeout,
		},
		{
			name:   "When the agent reports the byte ceiling it should be 413 ResponseTooLarge",
			status: agentlink.NewStatus(protocol.CodeResponseTooLarge, ""),
			code:   http.StatusRequestEntityTooLarge,
			reason: ReasonResponseTooLarge,
		},
		{
			name:   "When a connected agent does not implement the method it should be 501 CapabilityUnsupported",
			status: agentlink.NewStatus(protocol.CodeMethodNotSupported, ""),
			code:   http.StatusNotImplemented,
			reason: ReasonCapabilityUnsupported,
		},
		{
			name:   "When the agent reports a path outside the permitted root it should be 400 SourceNotPermitted",
			status: agentlink.NewStatus(protocol.CodeSourceNotPermitted, ""),
			code:   http.StatusBadRequest,
			reason: ReasonSourceNotPermitted,
		},
		{
			name:   "When the agent reports a source that is not a regular file it should be 422 SourceNotRegularFile",
			status: agentlink.NewStatus(protocol.CodeSourceNotRegularFile, ""),
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotRegularFile,
		},
		{
			name:   "When the agent reports an unreadable source it should be 422 SourceNotReadable",
			status: agentlink.NewStatus(protocol.CodeSourceNotReadable, ""),
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotReadable,
		},
		{
			name:   "When the agent reports a source that is not text it should be 422 SourceNotTextEncoded",
			status: agentlink.NewStatus(protocol.CodeSourceNotTextEncoded, ""),
			code:   http.StatusUnprocessableEntity,
			reason: ReasonSourceNotTextEncoded,
		},
		{
			name:   "When the result carries no reason it should be 502 RetrievalFailed rather than a success",
			status: &agentlink.Status{},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the result carries a reason this service does not map it should be 502 RetrievalFailed",
			status: &agentlink.Status{Code: "SomethingNewerThanThisBuild"},
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name: "When a cancel confirmation arrives where an outcome was expected it should be 502 RetrievalFailed",
			// Cancelled is never a reason a caller receives: by the time the
			// agent confirms one, the outcome was already fixed elsewhere.
			status: agentlink.NewStatus(protocol.CodeCancelled, ""),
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
	t.Run("When a condition is shared with the agent it should keep the caller's name for it", func(t *testing.T) {
		// Every outcome the agent can send maps onto the reason a caller
		// already matches against. A rename on either side would otherwise
		// surface as a reason absent from the documented table.
		for code, reason := range map[protocol.Code]string{
			protocol.CodeRetrievalFailed:      ReasonRetrievalFailed,
			protocol.CodeSourceNotFound:       ReasonSourceNotFound,
			protocol.CodeBootUnavailable:      ReasonBootUnavailable,
			protocol.CodeDeviceTimeout:        ReasonDeviceTimeout,
			protocol.CodeResponseTooLarge:     ReasonResponseTooLarge,
			protocol.CodeSourceNotPermitted:   ReasonSourceNotPermitted,
			protocol.CodeSourceNotRegularFile: ReasonSourceNotRegularFile,
			protocol.CodeSourceNotReadable:    ReasonSourceNotReadable,
			protocol.CodeSourceNotTextEncoded: ReasonSourceNotTextEncoded,
		} {
			assert.Equal(t, reason, statusFromLinkResult(agentlink.NewStatus(code, "x")).Reason)
		}
	})

	t.Run("When the unimplemented-arm code arrives it should be the one name that changes", func(t *testing.T) {
		got := statusFromLinkResult(agentlink.NewStatus(protocol.CodeMethodNotSupported, ""))
		assert.Equal(t, ReasonCapabilityUnsupported, got.Reason)
	})

	t.Run("When every defined code is sent it should map rather than fall through", func(t *testing.T) {
		// Cancelled is the one defined code with no caller-facing meaning:
		// the outcome is already fixed by the time it arrives.
		for _, code := range protocol.DefinedCodes() {
			if code == protocol.CodeOK || code == protocol.CodeCancelled {
				continue
			}
			got := statusFromLinkResult(agentlink.NewStatus(code, "x"))
			assert.NotContains(t, got.Message, "unmapped result code",
				"%s must have a deliberate mapping", protocol.CodeName(code))
		}
	})

	t.Run("When a device message is unbounded it should be trimmed before it reaches a caller", func(t *testing.T) {
		long := strings.Repeat("x", 4096)
		got := statusFromLinkResult(&agentlink.Status{Code: "Unmapped" + long})
		assert.Less(t, len(got.Message), 512)
	})
}
