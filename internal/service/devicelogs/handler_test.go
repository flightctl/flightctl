package devicelogs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/agentlink"
	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestNewServiceHandlerRequiresItsDependencies(t *testing.T) {
	log := logrus.New()

	t.Run("When the dispatcher is missing it should refuse to construct", func(t *testing.T) {
		_, err := NewServiceHandler(nil, nil, wire.DefaultMaxLines, log)
		require.Error(t, err)
	})

	t.Run("When the logger is missing it should refuse to construct", func(t *testing.T) {
		_, err := NewServiceHandler(nil, &agentlink.Dispatcher{}, wire.DefaultMaxLines, nil)
		require.Error(t, err)
	})
}

func TestNewServiceHandlerLineCap(t *testing.T) {
	devices := device.NewMockService(gomock.NewController(t))

	testCases := []struct {
		name     string
		maxLines int64
		expected int64
	}{
		{
			name:     "When a cap is configured it should be used",
			maxLines: 50,
			expected: 50,
		},
		{
			// A server reaching here with an unusable cap has already been
			// refused by config.Validate, so this is the belt rather than the
			// braces: an unconfigured composition still caps its responses.
			name:     "When no cap is configured it should fall back to the default",
			maxLines: 0,
			expected: wire.DefaultMaxLines,
		},
		{
			name:     "When the cap is negative it should fall back to the default",
			maxLines: -1,
			expected: wire.DefaultMaxLines,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewServiceHandler(devices, &agentlink.Dispatcher{}, tc.maxLines, logrus.New())
			require.NoError(t, err)
			require.Equal(t, tc.expected, handler.maxLines)
		})
	}
}

func TestSubmitStatus(t *testing.T) {
	handler := &ServiceHandler{log: logrus.New()}

	tests := []struct {
		name   string
		err    error
		code   int32
		reason string
	}{
		{
			name:   "When no link was found it should be 503 DeviceUnreachable",
			err:    fmt.Errorf("%w: dev-01", agentlink.ErrDeviceUnreachable),
			code:   http.StatusServiceUnavailable,
			reason: ReasonDeviceUnreachable,
		},
		{
			name:   "When the request was never accepted it should be 504 DeviceTimeout",
			err:    fmt.Errorf("%w: dev-01", agentlink.ErrDeviceTimeout),
			code:   http.StatusGatewayTimeout,
			reason: ReasonDeviceTimeout,
		},
		{
			name:   "When the owning replica is at capacity it should be 429 DeviceBusy",
			err:    fmt.Errorf("%w: replica-2", agentlink.ErrOverloaded),
			code:   http.StatusTooManyRequests,
			reason: ReasonDeviceBusy,
		},
		{
			name:   "When the outcome became ambiguous after submission it should be 502 RetrievalFailed",
			err:    fmt.Errorf("%w: owner lost", agentlink.ErrRetrievalFailed),
			code:   http.StatusBadGateway,
			reason: ReasonRetrievalFailed,
		},
		{
			name:   "When the failure is none of those it should be 500 rather than attributed to the device",
			err:    errors.New("redis refused the connection"),
			code:   http.StatusInternalServerError,
			reason: http.StatusText(http.StatusInternalServerError),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := handler.submitStatus(context.Background(), "dev-01", tt.err)
			assert.Equal(t, tt.code, status.Code)
			assert.Equal(t, tt.reason, status.Reason)
			assert.NotEmpty(t, status.Message)
		})
	}

	t.Run("When the caller went away it should produce a status that is never written", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Checked ahead of the error, because a submission that failed
		// because its caller left has no outcome worth attributing to the
		// device.
		status := handler.submitStatus(ctx, "dev-01", agentlink.ErrDeviceUnreachable)
		assert.Equal(t, int32(statusCodeClientClosedRequest), status.Code)
	})
}

func TestUnavailableServiceHandler(t *testing.T) {
	handler := NewUnavailableServiceHandler()

	t.Run("When a legal request arrives it should report that no link can be reached", func(t *testing.T) {
		stream, status := handler.GetDeviceLogs(context.Background(), uuid.New(), "dev-01",
			Request{Source: wire.SourceJournal})

		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusServiceUnavailable), status.Code)
		assert.Equal(t, ReasonDeviceUnreachable, status.Reason)
	})

	t.Run("When an illegal request arrives it should still be rejected on its parameters", func(t *testing.T) {
		// Answering 503 to a request that was never going to be legal would
		// send a caller looking at the device for a fault in their own query.
		_, status := handler.GetDeviceLogs(context.Background(), uuid.New(), "dev-01", Request{})

		assert.Equal(t, int32(http.StatusBadRequest), status.Code)
		assert.Equal(t, ReasonInvalidParameters, status.Reason)
	})
}

func TestGetDeviceLogsRefusesAnOldAgentBeforeDispatching(t *testing.T) {
	ctrl := gomock.NewController(t)
	devices := device.NewMockService(ctrl)
	devices.EXPECT().
		GetDevice(gomock.Any(), gomock.Any(), "dev-old").
		Return(deviceReporting("v1.4.0"), domain.StatusOK())

	// The dispatcher is deliberately nil. Nothing may reach it, so if the
	// capability check ever stops short-circuiting, this panics rather than
	// passing quietly with a request that was sent to a device that cannot
	// serve it.
	handler := &ServiceHandler{devices: devices, dispatcher: nil, log: logrus.New()}

	stream, status := handler.GetDeviceLogs(context.Background(), uuid.New(), "dev-old",
		Request{Source: wire.SourceJournal})

	assert.Nil(t, stream)
	assert.Equal(t, int32(http.StatusNotImplemented), status.Code)
	assert.Equal(t, ReasonCapabilityUnsupported, status.Reason)
}

func TestGetDeviceLogsValidatesBeforeReadingTheDevice(t *testing.T) {
	ctrl := gomock.NewController(t)
	devices := device.NewMockService(ctrl)
	// No GetDevice call is expected: a request that was never legal is
	// refused without a lookup, so a malformed request costs no database
	// read and the capability check never runs on it.
	handler := &ServiceHandler{devices: devices, dispatcher: nil, log: logrus.New()}

	_, status := handler.GetDeviceLogs(context.Background(), uuid.New(), "dev-01", Request{})

	assert.Equal(t, int32(http.StatusBadRequest), status.Code)
	assert.Equal(t, ReasonInvalidParameters, status.Reason)
}

// TestGetDeviceLogsCarriesTheDeviceLookupFailureUnchanged pins what a caller
// sees when the device itself cannot be read.
//
// The lookup's status is returned as it stands, so a caller's view of a
// missing device, a device in another organization or a database fault is
// the device service's answer and not a log-flavoured retelling of it.
// Nothing may reach the dispatcher, so it is left nil and a dispatch would
// panic rather than pass quietly.
func TestGetDeviceLogsCarriesTheDeviceLookupFailureUnchanged(t *testing.T) {
	testCases := []struct {
		name   string
		status domain.Status
	}{
		{
			name:   "When the device does not exist it should carry the lookup's own not-found",
			status: domain.StatusResourceNotFound(domain.DeviceKind, "dev-absent"),
		},
		{
			name:   "When the lookup itself fails it should carry that failure rather than blaming the device",
			status: domain.StatusInternalServerError("the device store is unavailable"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			devices := device.NewMockService(ctrl)
			devices.EXPECT().
				GetDevice(gomock.Any(), gomock.Any(), "dev-absent").
				Return(nil, tc.status)

			handler := &ServiceHandler{devices: devices, dispatcher: nil, log: logrus.New()}

			stream, status := handler.GetDeviceLogs(context.Background(), uuid.New(), "dev-absent",
				Request{Source: wire.SourceJournal})

			assert.Nil(t, stream)
			assert.Equal(t, tc.status, status, "the lookup's status reaches the caller as it stands")
		})
	}
}

// TestAnAbsentDeviceAndAnAbsentSourceAreTheSameCodeForDifferentReasons keeps
// the two things a caller can be told are missing apart.
//
// Both answer 404, and they mean opposite things: one says the name is not a
// device here, the other says the device is fine and the log it was asked for
// is not there. A caller branches on the reason -- the first is worth
// correcting, the second is worth retrying against another path -- so the
// reasons differing is the contract, not an accident of two code paths.
func TestAnAbsentDeviceAndAnAbsentSourceAreTheSameCodeForDifferentReasons(t *testing.T) {
	absentDevice := domain.StatusResourceNotFound(domain.DeviceKind, "dev-absent")
	absentSource := statusFromLinkResult(&protocol.Status{Reason: protocol.ReasonSourceNotFound})

	require.Equal(t, int32(http.StatusNotFound), absentDevice.Code)
	require.Equal(t, int32(http.StatusNotFound), absentSource.Code)

	require.Equal(t, ReasonSourceNotFound, absentSource.Reason)
	require.NotEqual(t, absentDevice.Reason, absentSource.Reason,
		"a device that is not here and a log that is not there must not read alike")
	require.NotEmpty(t, absentDevice.Message)
	require.NotEmpty(t, absentSource.Message)
}
