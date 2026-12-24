package domain

import (
	"errors"
	"fmt"
	"reflect"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/samber/lo"
)

// Validate checks the private device spec. Public validation covers the shared
// fields; firmware is private and is validated by the private model.
func (r PrivateDeviceSpec) Validate(fleetTemplate bool) []error {
	configResources, configErrs := configResourcesToPublic(r.ConfigResources)
	publicSpec := v1beta1.DeviceSpec{
		Applications:    r.Applications,
		Config:          r.Config,
		ConfigResources: configResources,
		Consoles:        r.Consoles,
		Decommissioning: r.Decommissioning,
		LogSessions:     r.LogSessions,
		Os:              r.Os,
		Resources:       r.Resources,
		Systemd:         r.Systemd,
		UpdatePolicy:    r.UpdatePolicy,
	}
	allErrs := publicSpec.Validate(fleetTemplate)
	allErrs = append(allErrs, configErrs...)
	if r.Firmware != nil {
		allErrs = append(allErrs, r.Firmware.Validate(fleetTemplate)...)
	}
	return allErrs
}

func configResourcesToPublic(in *[]PrivateConfigResource) (*[]v1beta1.ConfigResource, []error) {
	if in == nil {
		return nil, nil
	}
	out := make([]v1beta1.ConfigResource, 0, len(*in))
	var errs []error
	for i, resource := range *in {
		converted, err := configResourceToPublic(resource)
		if err != nil {
			errs = append(errs, fmt.Errorf("configResources[%d]: %w", i, err))
			continue
		}
		out = append(out, converted)
	}
	return &out, errs
}

func configResourceToPublic(in PrivateConfigResource) (v1beta1.ConfigResource, error) {
	var out v1beta1.ConfigResource
	kind, err := in.Discriminator()
	if err != nil {
		return out, err
	}
	switch kind {
	case string(PrivateRegistry):
		registry, err := in.AsPrivateRegistryConfigResource()
		if err != nil {
			return out, err
		}
		err = out.FromRegistryConfigResource(v1beta1.RegistryConfigResource{
			Access:                 registry.Access,
			CaCrt:                  registry.CaCrt,
			Name:                   registry.Name,
			Registry:               registry.Registry,
			Scheme:                 v1beta1.RegistryConfigResourceScheme(registry.Scheme),
			SkipServerVerification: registry.SkipServerVerification,
			Type:                   v1beta1.RegistryConfigResourceType(registry.Type),
		})
		return out, err
	case string(PrivateHttpConfigResourceTypeHttp):
		httpResource, err := in.AsPrivateHttpConfigResource()
		if err != nil {
			return out, err
		}
		err = out.FromHttpConfigResource(v1beta1.HttpConfigResource{
			HttpConfig: httpResource.HttpConfig,
			Name:       httpResource.Name,
			Repository: httpResource.Repository,
			Type:       v1beta1.HttpConfigResourceType(httpResource.Type),
			Url:        httpResource.Url,
		})
		return out, err
	default:
		return out, fmt.Errorf("unsupported config resource type %q", kind)
	}
}

func (d PrivateDevice) Validate() []error {
	allErrs := []error{}
	allErrs = append(allErrs, validation.ValidateResourceName(d.Metadata.Name)...)
	allErrs = append(allErrs, validation.ValidateLabels(d.Metadata.Labels)...)
	allErrs = append(allErrs, validation.ValidateAnnotations(d.Metadata.Annotations)...)
	if d.Spec != nil {
		allErrs = append(allErrs, d.Spec.Validate(false)...)
	}
	return allErrs
}

func (d *PrivateDevice) ValidateUpdate(newObj *PrivateDevice) []error {
	return validatePrivateImmutableCoreFields(d.Metadata.Name, newObj.Metadata.Name,
		d.ApiVersion, newObj.ApiVersion,
		d.Kind, newObj.Kind,
		d.Status, newObj.Status)
}

func (r PrivateEnrollmentRequest) Validate() []error {
	allErrs := []error{}
	allErrs = append(allErrs, validation.ValidateResourceName(r.Metadata.Name)...)
	allErrs = append(allErrs, validation.ValidateLabels(r.Metadata.Labels)...)
	allErrs = append(allErrs, validation.ValidateAnnotations(r.Metadata.Annotations)...)
	allErrs = append(allErrs, validation.ValidateCSRWithTCGSupport([]byte(r.Spec.Csr))...)
	if r.Spec.OsMode != nil && *r.Spec.OsMode != OsModeImage && *r.Spec.OsMode != OsModePackage {
		allErrs = append(allErrs, fmt.Errorf("spec.osMode: invalid value %q (must be %q or %q)", *r.Spec.OsMode, OsModeImage, OsModePackage))
	}
	return allErrs
}

func (er *PrivateEnrollmentRequest) ValidateUpdate(newObj *PrivateEnrollmentRequest) []error {
	return validatePrivateImmutableCoreFields(er.Metadata.Name, newObj.Metadata.Name,
		er.ApiVersion, newObj.ApiVersion,
		er.Kind, newObj.Kind,
		er.Status, newObj.Status)
}

func (r PrivateFleet) Validate() []error {
	allErrs := []error{}
	allErrs = append(allErrs, validation.ValidateResourceName(r.Metadata.Name)...)
	allErrs = append(allErrs, validation.ValidateLabels(r.Metadata.Labels)...)
	allErrs = append(allErrs, validation.ValidateAnnotations(r.Metadata.Annotations)...)
	allErrs = append(allErrs, r.Spec.Selector.Validate()...)
	allErrs = append(allErrs, r.Spec.RolloutPolicy.Validate()...)
	allErrs = append(allErrs, r.Spec.Template.Spec.Validate(true)...)
	return allErrs
}

func (f *PrivateFleet) ValidateUpdate(newObj *PrivateFleet) []error {
	return validatePrivateImmutableCoreFields(f.Metadata.Name, newObj.Metadata.Name,
		f.ApiVersion, newObj.ApiVersion,
		f.Kind, newObj.Kind,
		f.Status, newObj.Status)
}

func (tv PrivateTemplateVersion) Validate() []error {
	allErrs := []error{}
	allErrs = append(allErrs, validation.ValidateResourceName(tv.Metadata.Name)...)
	allErrs = append(allErrs, validation.ValidateResourceOwner(tv.Metadata.Owner, lo.ToPtr(FleetKind))...)
	_, passedOwnerResource, _ := util.GetResourceOwner(tv.Metadata.Owner)
	if passedOwnerResource != tv.Spec.Fleet {
		allErrs = append(allErrs, errors.New("metadata.owner and spec.fleet must match"))
	}
	return allErrs
}

func validatePrivateImmutableCoreFields(currentName, newName *string, currentAPIVersion, newAPIVersion, currentKind, newKind string, currentStatus, newStatus interface{}) []error {
	var errs []error
	if newName == nil || *currentName != *newName {
		errs = append(errs, fmt.Errorf("metadata.name is immutable"))
	}
	if currentAPIVersion != newAPIVersion {
		errs = append(errs, fmt.Errorf("apiVersion is immutable"))
	}
	if currentKind != newKind {
		errs = append(errs, fmt.Errorf("kind is immutable"))
	}
	if !reflect.DeepEqual(currentStatus, newStatus) {
		errs = append(errs, fmt.Errorf("status is immutable"))
	}
	return errs
}
