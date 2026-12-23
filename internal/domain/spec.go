package domain

import (
	_ "embed"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/pkg/openapi"
	"github.com/getkin/kin-openapi/openapi3"
)

//go:embed internal_openapi.yaml
var privateSpecYAML []byte

var privateSpec = openapi.NewDocument(privateSpecYAML, map[string][]byte{
	"../../api/core/v1beta1/openapi.yaml": v1beta1.SpecYAML(),
})

// GetPrivateSpec returns the private firmware-bearing OpenAPI document. It is
// used only for build-time validation of private domain values.
func GetPrivateSpec() (*openapi3.T, error) {
	return privateSpec.Spec()
}

func getPrivateSpec() (*openapi3.T, error) {
	return GetPrivateSpec()
}
