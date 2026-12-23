package v1beta1

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFirmwareUpdaterIsOutsidePublicCoreAPI(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)

	for _, schema := range []string{"DeviceSpec", "DeviceStatus"} {
		require.NotContains(t, spec.Components.Schemas[schema].Value.Properties, "firmware")
	}
	for _, schema := range []string{
		"FirmwareSpec",
		"FirmwareStatus",
		"FirmwareUpdaterSpec",
		"FirmwareAttemptStatus",
		"HttpConfigResourceConsumer",
	} {
		require.NotContains(t, spec.Components.Schemas, schema)
	}
	require.NotContains(t, spec.Components.Schemas["HttpConfigResource"].Value.Properties, "consumer")
	require.NotContains(t, spec.Components.Schemas["HttpConfigResource"].Value.Required, "consumer")
}

func TestFirmwareIsAbsentFromPublicCoreOpenAPI(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)

	document, err := json.Marshal(spec)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(string(document)), "firmware")
}
