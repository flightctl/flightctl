package v1beta1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeviceLogsOperationLeavesAuthenticationToMiddleware(t *testing.T) {
	require := require.New(t)

	spec, err := GetSpec()
	require.NoError(err)

	item := spec.Paths.Find("/devices/{name}/logs")
	require.NotNil(item, "the device logs path should be declared")
	require.NotNil(item.Get)

	// The request validator runs without an authenticator, so an
	// operation-level security requirement would refuse every caller before
	// the authentication middleware ever ran.
	require.Nil(item.Get.Security)

	rbac, ok := item.Get.Extensions["x-rbac"].(map[string]any)
	require.True(ok, "the operation should declare the permission it needs")
	require.Equal("devices/logs", rbac["resource"])
	require.Equal("get", rbac["action"])

	require.Equal("devices/logs", item.Extensions["x-resource"])
}

func TestDeviceLogsResponseIsNewlineDelimitedJSON(t *testing.T) {
	require := require.New(t)

	spec, err := GetSpec()
	require.NoError(err)

	operation := spec.Paths.Find("/devices/{name}/logs").Get
	success := operation.Responses.Status(200)
	require.NotNil(success)
	require.Contains(success.Value.Content, "application/jsonl")
	require.NotContains(success.Value.Content, "application/json",
		"the success body is a stream of records, not a single document")

	// Every failure a caller can be shown carries an ordinary Status body.
	for _, code := range []int{400, 401, 403, 404, 413, 422, 429, 500, 501, 502, 503, 504} {
		failure := operation.Responses.Status(code)
		require.NotNil(failure, "status %d should be declared", code)
		require.Contains(failure.Value.Content, "application/json", "status %d", code)
	}

	// A device the control plane knows cannot answer is reported as the same
	// unavailability as one that never calls back, so the endpoint declares no
	// status of its own for it.
	require.Nil(operation.Responses.Status(409), "409 is not part of this endpoint's contract")
}

func TestDeviceLogRecordCarriesContentOrStatus(t *testing.T) {
	require := require.New(t)

	spec, err := GetSpec()
	require.NoError(err)

	record := spec.Components.Schemas["DeviceLogRecord"]
	require.NotNil(record)
	for _, property := range []string{"content", "backlogComplete", "truncated", "rotated", "status"} {
		require.Contains(record.Value.Properties, property)
	}
	require.Empty(record.Value.Required, "a record is either content or a terminal status, so nothing is always present")
}

func TestDeviceLogSessionCarriesOnlyAnExpiringIdentifier(t *testing.T) {
	require := require.New(t)

	spec, err := GetSpec()
	require.NoError(err)

	session := spec.Components.Schemas["DeviceLogSession"]
	require.NotNil(session)
	require.ElementsMatch([]string{"sessionID", "expiresAt"}, session.Value.Required)
	require.Len(session.Value.Properties, 2,
		"the query must not travel in the rendered spec, only the identifier and its expiry")
}
