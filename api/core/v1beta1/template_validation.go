package v1beta1

// ValidateTemplateParameters validates template syntax, supported fields, and
// function calls in a fleet-template string.
func ValidateTemplateParameters(value *string, path string, fleetTemplate bool) (bool, []error) {
	return validateParametersInString(value, path, fleetTemplate)
}
