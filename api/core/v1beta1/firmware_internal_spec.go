package v1beta1

import (
	_ "embed"

	"github.com/flightctl/flightctl/pkg/openapi"
	"github.com/getkin/kin-openapi/openapi3"
)

// firmwareInternalSpecYAML contains the retained firmware schemas used by the
// dormant implementation. It is intentionally separate from openapi.yaml so
// the served v1beta1 contract does not publish firmware.
//
//go:embed firmware_internal_openapi.yaml
var firmwareInternalSpecYAML []byte

var firmwareInternalSpec = openapi.NewDocument(firmwareInternalSpecYAML, nil)

// GetFirmwareInternalSpec returns the non-served schema used to validate
// retained firmware data.
func GetFirmwareInternalSpec() (*openapi3.T, error) {
	return firmwareInternalSpec.Spec()
}
