package domain

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"
)

func TestPrivateOpenAPIRetainsFirmwareGraph(t *testing.T) {
	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = true
	spec, err := loader.LoadFromFile("internal_openapi.yaml")
	require.NoError(t, err)
	require.Zero(t, spec.Paths.Len())

	deviceSpec := spec.Components.Schemas["PrivateDeviceSpec"].Value
	require.Contains(t, deviceSpec.Properties, "firmware")

	deviceStatus := spec.Components.Schemas["PrivateDeviceStatus"].Value
	require.Contains(t, deviceStatus.Properties, "firmware")

	httpResource := spec.Components.Schemas["PrivateHttpConfigResource"].Value
	require.Contains(t, httpResource.Properties, "consumer")

	statusDetails := spec.Components.Schemas["PrivateStatusDetails"].Value
	require.Contains(t, statusDetails.Properties, "firmware")
}
