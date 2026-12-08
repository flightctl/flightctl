package renderercapability

import "github.com/flightctl/flightctl/internal/domain"

// templateFuncCapabilities maps a gated fleet template function to the
// capability token a renderer advertises when it can evaluate the function.
//
// The mapping lives here, beside the tokens, so that adding a gated function
// is one entry rather than a new gate.
var templateFuncCapabilities = map[string]string{
	domain.DeviceHasImageModeFunc: CapabilityDeviceHasImageMode,
}

// CapabilityForTemplateFunc returns the capability token gating a template
// function, reporting false for a function that is not gated.
func CapabilityForTemplateFunc(name string) (string, bool) {
	capability, ok := templateFuncCapabilities[name]
	return capability, ok
}
