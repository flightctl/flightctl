package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeviceLogsEndpointMetadata verifies that the x-resource/x-rbac annotations
// on GET /devices/{name}/logs reach the generated metadata registry, which is what
// the authorization middleware consults to decide which resource and action to
// check. Without this entry the endpoint would be served without an authorization
// decision, so the mapping is pinned here rather than left to the generator.
func TestDeviceLogsEndpointMetadata(t *testing.T) {
	t.Run("When the devices/logs route is looked up it should carry the subresource and the get action", func(t *testing.T) {
		meta, ok := APIMetadataMap["GET:/devices/{name}/logs"]
		require.True(t, ok, "no metadata registered for the device logs endpoint")
		assert.Equal(t, "devices/logs", meta.Resource)
		assert.Equal(t, "get", meta.Action)
		assert.Equal(t, "getDeviceLogs", meta.OperationID)
	})

	t.Run("When a concrete device logs path is resolved it should match the templated route", func(t *testing.T) {
		meta := MetadataResolver.Match("GET", "/api/v1/devices/some-device/logs", "")
		require.NotNil(t, meta, "the resolver did not match a concrete device logs path")
		assert.Equal(t, "devices/logs", meta.Resource)
		assert.Equal(t, "get", meta.Action)
	})

	t.Run("When the device logs resource constant is used it should match the authz resource name", func(t *testing.T) {
		// The genroles generator and internal/auth/authz/static.go both key off
		// this exact string; a rename on either side must not pass silently.
		assert.Equal(t, "devices/logs", API_RESOURCE_DEVICES_LOGS)
	})

	t.Run("When the device console routes are looked up they should be unchanged", func(t *testing.T) {
		// The point of devices/logs is that it is separable from console access,
		// so the console routes must keep their own distinct resources.
		console, ok := APIMetadataMap["GET:/ws/v1/devices/{name}/console"]
		require.True(t, ok, "no metadata registered for the device console endpoint")
		assert.Equal(t, "devices/console", console.Resource)

		appConsole, ok := APIMetadataMap["GET:/ws/v1/devices/{name}/applications/{appname}/console"]
		require.True(t, ok, "no metadata registered for the application console endpoint")
		assert.Equal(t, "devices/applications/console", appConsole.Resource)
	})
}
