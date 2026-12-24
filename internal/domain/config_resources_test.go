package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrivateDeviceSpecValidationSurfacesConfigResourceErrors(t *testing.T) {
	t.Run("When a stored config resource has an unknown type it should report a validation error", func(t *testing.T) {
		resources := []ConfigResource{
			decodePrivateConfigResourceForTest(t, `{"type":"unknown","name":"bad"}`),
		}
		_, errs := configResourcesToPublic(&resources)
		require.NotEmpty(t, errs)
		require.Contains(t, errs[0].Error(), "configResources[0]")
	})

	t.Run("When an ordinary HTTP resource has no consumer it should pass public validation", func(t *testing.T) {
		resources := []ConfigResource{
			decodePrivateConfigResourceForTest(t, `{"name":"http:vendor","type":"http","repository":"vendor","url":"https://repo.example.com"}`),
		}
		require.Empty(t, ValidateConfigResources(resources))
	})

	t.Run("When an internal HTTP resource has no consumer it should fail internal validation", func(t *testing.T) {
		resources := []ConfigResource{
			decodePrivateConfigResourceForTest(t, `{"name":"http:vendor","type":"http","repository":"vendor","url":"https://repo.example.com"}`),
		}
		errs := ValidateConfigResourcesInternal(resources)
		require.NotEmpty(t, errs)
		require.Contains(t, errs[0].Error(), "consumer is required")
	})
}

func decodePrivateConfigResourceForTest(t *testing.T, raw string) ConfigResource {
	t.Helper()
	var resource ConfigResource
	require.NoError(t, json.Unmarshal([]byte(raw), &resource))
	return resource
}
