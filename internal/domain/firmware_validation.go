package domain

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// PrivateFirmwareErrorReasonResourceLimitExceeded is the reason of a firmware error
// that reports an exceeded resource budget.
const PrivateFirmwareErrorReasonResourceLimitExceeded = "ResourceLimitExceeded"

const (
	firmwareStandaloneTemplateDetail = "template parameters are only supported in fleet templates"
	firmwareConfigKeyTemplateDetail  = "template parameters are not supported in configuration keys"
	firmwareNameDetail               = "must be a lowercase RFC 1123 label of at most 63 characters: lowercase alphanumeric characters or '-', starting and ending with an alphanumeric character"
)

const (
	firmwareConfigMaxDepth  = 64
	firmwareConfigMaxNodes  = 10000
	firmwareConfigMaxErrors = 100
)

var (
	firmwareComponentNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

	firmwareAttemptPhases = []PrivateFirmwareAttemptPhase{
		PrivateFirmwareAttemptPhasePreparing,
		PrivateFirmwareAttemptPhaseWaitingForPolicy,
		PrivateFirmwareAttemptPhaseStaging,
		PrivateFirmwareAttemptPhaseAwaitingReboot,
		PrivateFirmwareAttemptPhaseVerifying,
		PrivateFirmwareAttemptPhaseSucceeded,
		PrivateFirmwareAttemptPhaseFailed,
		PrivateFirmwareAttemptPhaseCanceled,
	}
	firmwareCancellationReasons = []PrivateFirmwareCancellationReason{PrivateFirmwareCancellationReasonSuperseded}
	firmwareComponentTypes      = []PrivateFirmwareComponentType{PrivateFirmwareComponentTypeFirmware, PrivateFirmwareComponentTypeOverlay}
	firmwareComponentStates     = []PrivateFirmwareComponentState{
		PrivateFirmwareComponentStateUnknown,
		PrivateFirmwareComponentStatePending,
		PrivateFirmwareComponentStateActive,
		PrivateFirmwareComponentStateFailed,
	}
)

// Validate checks the common firmware envelope. The approved updater release
// defines the contents and template permissions of updater.config.
func (f PrivateFirmwareSpec) Validate(fleetTemplate bool) []error {
	path := field.NewPath("spec", "firmware")
	var errs []error
	if f.RetryGeneration != nil && *f.RetryGeneration < 0 {
		errs = append(errs, field.Invalid(path.Child("retryGeneration"), *f.RetryGeneration, "must be greater than or equal to 0"))
	}
	return append(errs, validatePrivateFirmwareUpdater(f.Updater, path.Child("updater"), fleetTemplate)...)
}

// UpdaterIdentityTemplated reports whether updater.name or updater.version
// contains template parameters. Such an updater release can only be resolved
// once the template is rendered for a device.
func (f PrivateFirmwareSpec) UpdaterIdentityTemplated() bool {
	return hasTemplateParameters(f.Updater.Name) || hasTemplateParameters(f.Updater.Version)
}

// Validate checks the structure of reported firmware status: enumerated
// values, the cancellation reason of canceled attempts and the required
// fields of firmware errors.
func (s PrivateFirmwareStatus) Validate() []error {
	path := field.NewPath("status", "firmware")
	var errs []error
	if s.ObservedBootTimeNs != nil && *s.ObservedBootTimeNs < 0 {
		errs = append(errs, field.Invalid(path.Child("observedBootTimeNs"), *s.ObservedBootTimeNs, "must not be negative"))
	}
	errs = append(errs, validatePrivateFirmwareRequiredStrings(path, map[string]string{"bootID": s.BootID})...)
	if s.Support != nil {
		if s.Support.ApiVersion < 1 {
			errs = append(errs, field.Invalid(path.Child("support", "apiVersion"), s.Support.ApiVersion, "must be greater than or equal to 1"))
		}
		for i, updater := range s.Support.Updaters {
			errs = append(errs, validatePrivateFirmwareRequiredStrings(path.Child("support", "updaters").Index(i), map[string]string{
				"name": updater.Name, "version": updater.Version, "buildDigest": updater.BuildDigest, "schemaDigest": updater.SchemaDigest,
			})...)
		}
	}
	if s.Attempt != nil {
		errs = append(errs, validatePrivateFirmwareAttempt(*s.Attempt, path.Child("attempt"))...)
	}
	names := map[string]struct{}{}
	for i, component := range s.Components {
		componentPath := path.Child("components").Index(i)
		errs = append(errs, validatePrivateFirmwareRequiredStrings(componentPath, map[string]string{"name": component.Name, "bootID": component.BootID})...)
		if component.Name != "" && !firmwareComponentNamePattern.MatchString(component.Name) {
			errs = append(errs, field.Invalid(componentPath.Child("name"), component.Name, firmwareNameDetail))
		}
		errs = append(errs, checkPrivateFirmwareNameUnique(component.Name, componentPath.Child("name"), names)...)
		if component.Selected != nil {
			source := component.Selected.Source
			errs = append(errs, validatePrivateFirmwareRequiredStrings(componentPath.Child("selected", "source"), map[string]string{"kind": source.Kind, "identity": source.Identity, "digest": source.Digest})...)
		}
		if component.Observation != nil && component.Observation.Backend != nil {
			backend := component.Observation.Backend
			errs = append(errs, validatePrivateFirmwareRequiredStrings(componentPath.Child("observation", "backend"), map[string]string{"updater": backend.Updater, "schemaDigest": backend.SchemaDigest})...)
		}
		errs = append(errs, validatePrivateFirmwareEnum(component.Type, firmwareComponentTypes, componentPath.Child("type"))...)
		errs = append(errs, validatePrivateFirmwareEnum(component.State, firmwareComponentStates, componentPath.Child("state"))...)
		if component.Error != nil {
			errs = append(errs, validatePrivateFirmwareError(*component.Error, componentPath.Child("error"))...)
		}
	}
	return errs
}

func hasTemplateParameters(s string) bool {
	return strings.Contains(s, "{{")
}

// validateTemplatablePrivateFirmwareString checks a required string that a fleet
// template may parameterize. A parameterized value is checked for template
// syntax only, because its own value is known only after rendering.
func validateTemplatablePrivateFirmwareString(value string, path *field.Path, fleetTemplate bool) []error {
	if !hasTemplateParameters(value) {
		if value == "" {
			return []error{field.Required(path, "")}
		}
		return nil
	}
	if !fleetTemplate {
		return []error{field.Invalid(path, value, firmwareStandaloneTemplateDetail)}
	}
	_, errs := validateParametersInString(&value, path.String(), true)
	return errs
}

// validateFixedPrivateFirmwareString checks a required string that must be literal.
func validatePrivateFirmwareUpdater(updater PrivateFirmwareUpdaterSpec, path *field.Path, fleetTemplate bool) []error {
	var errs []error
	errs = append(errs, validateTemplatablePrivateFirmwareString(updater.Name, path.Child("name"), fleetTemplate)...)
	errs = append(errs, validateTemplatablePrivateFirmwareString(updater.Version, path.Child("version"), fleetTemplate)...)
	if updater.Config == nil {
		return append(errs, field.Required(path.Child("config"), "must be a JSON object"))
	}
	return append(errs, validatePrivateFirmwareConfigTemplates(updater.Config, path.Child("config"), fleetTemplate)...)
}

type firmwareConfigTemplateValidator struct {
	fleetTemplate bool
	depth         int
	nodes         int
	errs          []error
}

// validatePrivateFirmwareConfigTemplates walks decoded updater configuration and
// checks every template parameter in it. Keys are never templatable, and
// standalone devices accept no template parameters at all.
func validatePrivateFirmwareConfigTemplates(value any, path *field.Path, fleetTemplate bool) []error {
	validator := &firmwareConfigTemplateValidator{fleetTemplate: fleetTemplate}
	validator.walk(value, path)
	return validator.errs
}

func (v *firmwareConfigTemplateValidator) full() bool {
	return len(v.errs) >= firmwareConfigMaxErrors
}

func (v *firmwareConfigTemplateValidator) addErrors(errs ...error) {
	for _, err := range errs {
		if err == nil || v.full() {
			continue
		}
		v.errs = append(v.errs, err)
	}
}

func (v *firmwareConfigTemplateValidator) walk(value any, path *field.Path) {
	if v.full() {
		return
	}
	v.nodes++
	if v.nodes > firmwareConfigMaxNodes {
		v.addErrors(field.Invalid(path, value, "firmware configuration must contain at most 10000 values"))
		return
	}
	if v.depth >= firmwareConfigMaxDepth {
		v.addErrors(field.Invalid(path, value, "firmware configuration must not nest deeper than 64 levels"))
		return
	}

	switch typedValue := value.(type) {
	case map[string]any:
		keys := lo.Keys(typedValue)
		slices.Sort(keys)
		v.depth++
		defer func() { v.depth-- }()
		for _, key := range keys {
			if v.full() || v.nodes > firmwareConfigMaxNodes {
				return
			}
			keyPath := path.Child(key)
			if hasTemplateParameters(key) {
				v.addErrors(field.Invalid(keyPath, key, firmwareConfigKeyTemplateDetail))
			}
			v.walk(typedValue[key], keyPath)
		}
	case []any:
		v.depth++
		defer func() { v.depth-- }()
		for i, item := range typedValue {
			if v.full() || v.nodes > firmwareConfigMaxNodes {
				return
			}
			v.walk(item, path.Index(i))
		}
	case string:
		if !hasTemplateParameters(typedValue) {
			return
		}
		if !v.fleetTemplate {
			v.addErrors(field.Invalid(path, typedValue, firmwareStandaloneTemplateDetail))
			return
		}
		_, errs := validateParametersInString(&typedValue, path.String(), true)
		v.addErrors(errs...)
	}
}

func checkPrivateFirmwareNameUnique(name string, path *field.Path, names map[string]struct{}) []error {
	if name == "" {
		return nil
	}
	if _, seen := names[name]; seen {
		return []error{field.Duplicate(path, name)}
	}
	names[name] = struct{}{}
	return nil
}

func validatePrivateFirmwareAttempt(attempt PrivateFirmwareAttemptStatus, path *field.Path) []error {
	var errs []error
	errs = append(errs, validatePrivateFirmwareRequiredStrings(path, map[string]string{"id": attempt.Id, "renderedVersion": attempt.RenderedVersion, "specHash": attempt.SpecHash})...)
	if attempt.Updater != nil {
		u := attempt.Updater
		errs = append(errs, validatePrivateFirmwareRequiredStrings(path.Child("updater"), map[string]string{"name": u.Name, "version": u.Version, "buildDigest": u.BuildDigest, "schemaDigest": u.SchemaDigest, "configDigest": u.ConfigDigest})...)
	}
	for i, action := range attempt.Recovery {
		errs = append(errs, validatePrivateFirmwareRequiredStrings(path.Child("recovery").Index(i), map[string]string{"code": action.Code, "message": action.Message})...)
	}
	errs = append(errs, validatePrivateFirmwareEnum(attempt.Phase, firmwareAttemptPhases, path.Child("phase"))...)
	if attempt.RetryGeneration < 0 {
		errs = append(errs, field.Invalid(path.Child("retryGeneration"), attempt.RetryGeneration, "must be greater than or equal to 0"))
	}
	reasonPath := path.Child("cancellationReason")
	switch {
	case attempt.CancellationReason != nil:
		errs = append(errs, validatePrivateFirmwareEnum(*attempt.CancellationReason, firmwareCancellationReasons, reasonPath)...)
	case attempt.Phase == PrivateFirmwareAttemptPhaseCanceled:
		errs = append(errs, field.Required(reasonPath, "required when the attempt phase is Canceled"))
	}
	if attempt.Error != nil {
		errs = append(errs, validatePrivateFirmwareError(*attempt.Error, path.Child("error"))...)
	}
	return errs
}

// validatePrivateFirmwareError checks the required fields of a firmware error and
// that it names an exceeded budget exactly when its reason is
// ResourceLimitExceeded. Whether the named budget exists depends on the
// updater release and is checked by the service.
func validatePrivateFirmwareError(firmwareErr PrivateFirmwareError, path *field.Path) []error {
	var errs []error
	if firmwareErr.Reason == "" {
		errs = append(errs, field.Required(path.Child("reason"), ""))
	}
	if firmwareErr.Message == "" {
		errs = append(errs, field.Required(path.Child("message"), ""))
	}
	if firmwareErr.Phase != nil {
		errs = append(errs, validatePrivateFirmwareEnum(*firmwareErr.Phase, firmwareAttemptPhases, path.Child("phase"))...)
	}
	budgetPath := path.Child("exceededBudget")
	switch {
	case firmwareErr.Reason == "":
		// Without a reason, the budget rule cannot apply; the missing reason is reported above.
	case firmwareErr.Reason == PrivateFirmwareErrorReasonResourceLimitExceeded && lo.FromPtr(firmwareErr.ExceededBudget) == "":
		errs = append(errs, field.Required(budgetPath, "a "+PrivateFirmwareErrorReasonResourceLimitExceeded+" error must name the exceeded budget"))
	case firmwareErr.Reason != PrivateFirmwareErrorReasonResourceLimitExceeded && firmwareErr.ExceededBudget != nil:
		errs = append(errs, field.Forbidden(budgetPath, "only a "+PrivateFirmwareErrorReasonResourceLimitExceeded+" error may name an exceeded budget"))
	}
	return errs
}

func validatePrivateFirmwareEnum[T ~string](value T, allowed []T, path *field.Path) []error {
	if value == "" {
		return []error{field.Required(path, "")}
	}
	if !slices.Contains(allowed, value) {
		return []error{field.NotSupported(path, value, allowed)}
	}
	return nil
}

func validatePrivateFirmwareRequiredStrings(path *field.Path, values map[string]string) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if values[name] == "" {
			errs = append(errs, field.Required(path.Child(name), ""))
		}
	}
	return errs
}

func validateParametersInString(value *string, path string, fleetTemplate bool) (bool, []error) {
	return v1beta1.ValidateTemplateParameters(value, path, fleetTemplate)
}
