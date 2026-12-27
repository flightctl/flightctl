package model

import (
	"fmt"
	"strings"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store/selector"
)

// Define additional custom selectors for various resources,
// including Device, Fleet, EnrollmentRequest, ResourceSync, Repository,
// and CertificateSigningRequest. Each resource is equipped with a set of selectors
// that map field paths to their corresponding types.
type selectorToTypeMap map[selector.SelectorName]selector.SelectorType

var (
	deviceEnrollmentCredentialSelectors = map[selector.SelectorName]selector.SelectorField{
		selector.NewSelectorName("status.enrollmentCredential.revoked"): {
			Type:      selector.Bool,
			FieldName: "(CASE WHEN devices.service_conditions #>> '{enrollmentCredential,override}' IS NOT NULL THEN 'false' ELSE devices.service_conditions #>> '{enrollmentCredential,revoked}' END)",
			FieldType: "jsonb",
		},
		selector.NewSelectorName("status.enrollmentCredential.override"): {
			Type:      selector.Jsonb,
			FieldName: "(NULLIF(devices.service_conditions #> '{enrollmentCredential,override}', 'null'::jsonb))",
			FieldType: "jsonb",
		},
	}
	deviceDerivedSelectors = selectorToTypeMap{
		selector.NewSelectorName("enrollmentCertificateName"): selector.String,
		selector.NewSelectorName("enrollmentCertificateUid"):  selector.UUID,
		selector.NewSelectorName("status.updateStage"):        selector.String,
	}
	deviceStatusSelectors = selectorToTypeMap{
		selector.NewSelectorName("status.firmware.attempt.phase"):     selector.String,
		selector.NewSelectorName("status.firmware.support.supported"): selector.Bool,
		selector.NewSelectorName("status.summary.status"):             selector.String,
		selector.NewSelectorName("status.applicationsSummary.status"): selector.String,
		selector.NewSelectorName("status.updated.status"):             selector.String,
		selector.NewSelectorName("status.lifecycle.status"):           selector.String,
		selector.NewSelectorName("status.capabilities.osMode"):        selector.String,
		selector.NewSelectorName("status.systemInfo.osMode"):          selector.String,
		selector.NewSelectorName("status.systemInfo.deltaEligible"):   selector.Bool,
	}
	fleetSpecSelectors = selectorToTypeMap{
		selector.NewSelectorName("spec.template.spec.os.image"): selector.String,
	}
	enrollmentRequestStatusSelectors = selectorToTypeMap{
		selector.NewSelectorName("status.approval.approved"):         selector.Bool,
		selector.NewSelectorName("status.certificate"):               selector.String,
		selector.NewSelectorName("status.enrollmentCertificateName"): selector.String,
	}
	resourceSyncSpecSelectors = selectorToTypeMap{
		selector.NewSelectorName("spec.repository"): selector.String,
		selector.NewSelectorName("spec.type"):       selector.String,
	}
	resourceSyncRepositoryUIDSelector = selector.NewSelectorName("repositoryUid")
	repositorySpecSelectors           = selectorToTypeMap{
		selector.NewSelectorName("spec.type"): selector.String,
		selector.NewSelectorName("spec.url"):  selector.String,
	}
	// OCI-specific selectors (only fields unique to OciRepoSpec)
	ociRepositorySpecSelectors = selectorToTypeMap{
		selector.NewSelectorName("spec.type"):               selector.String,
		selector.NewSelectorName("spec.registry"):           selector.String,
		selector.NewSelectorName("spec.accessMode"):         selector.String,
		selector.NewSelectorName("spec.deltaStorageTarget"): selector.Bool,
	}
	certificateSigningRequestStatusSelectors = selectorToTypeMap{
		selector.NewSelectorName("status.certificate"): selector.String,
	}
)

func (m *Device) MapSelectorName(name selector.SelectorName) []selector.SelectorName {
	if strings.EqualFold("metadata.nameOrAlias", name.String()) {
		return []selector.SelectorName{
			selector.NewSelectorName("metadata.name"),
			selector.NewSelectorName("metadata.alias"),
		}
	}
	return nil
}

func (m *Device) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if name.String() == "status.updateStage" {
		return nil, selector.NewSelectorError(flterrors.ErrFieldSelectorParseFailed,
			fmt.Errorf("status.updateStage is supported only by the device list query"))
	}
	if name.String() == "enrollmentCertificateName" {
		return &selector.SelectorField{
			Type:      selector.String,
			FieldName: "(SELECT er.status->>'enrollmentCertificateName' FROM enrollment_requests er WHERE er.org_id = devices.org_id AND er.name = devices.name AND er.deleted_at IS NULL)",
		}, nil
	}
	if name.String() == "enrollmentCertificateUid" {
		return &selector.SelectorField{
			Type:      selector.UUID,
			FieldName: "(SELECT er.enrollment_certificate_uid FROM enrollment_requests er WHERE er.org_id = devices.org_id AND er.name = devices.name AND er.deleted_at IS NULL)",
		}, nil
	}
	if field, exists := deviceEnrollmentCredentialSelectors[name]; exists {
		return &field, nil
	}
	if typ, exists := deviceStatusSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for device")
}

func (m *Device) ListSelectors() selector.SelectorNameSet {
	keys := make([]selector.SelectorName, 0, len(deviceStatusSelectors)+len(deviceDerivedSelectors)+len(deviceEnrollmentCredentialSelectors))
	for sn := range deviceStatusSelectors {
		keys = append(keys, sn)
	}
	for sn := range deviceDerivedSelectors {
		keys = append(keys, sn)
	}
	for sn := range deviceEnrollmentCredentialSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(selector.NewSelectorName("metadata.nameOrAlias")).Add(keys...)
}

// MapSelectorName selects an event by UID with its name, because both are the same.
func (e *Event) MapSelectorName(name selector.SelectorName) []selector.SelectorName {
	if name.String() == "metadata.uid" {
		return []selector.SelectorName{selector.NewSelectorName("metadata.name")}
	}
	return nil
}

func (e *Event) ListSelectors() selector.SelectorNameSet {
	return selector.NewSelectorFieldNameSet().Add(selector.NewSelectorName("metadata.uid"))
}

func (m *DeviceLabel) MapSelectorName(name selector.SelectorName) []selector.SelectorName {
	if strings.EqualFold("metadata.labels.keyOrValue", name.String()) {
		return []selector.SelectorName{
			selector.NewSelectorName("metadata.labels.key"),
			selector.NewSelectorName("metadata.labels.value"),
		}
	}
	return nil
}

func (m *DeviceLabel) ListSelectors() selector.SelectorNameSet {
	return selector.NewSelectorFieldNameSet().Add(selector.NewSelectorName("metadata.labels.keyOrValue"))
}

func (m *Fleet) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if typ, exists := fleetSpecSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for fleet")
}

func (m *Fleet) ListSelectors() selector.SelectorNameSet {
	keys := make([]selector.SelectorName, 0, len(fleetSpecSelectors))
	for sn := range fleetSpecSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(keys...)
}

func (m *EnrollmentRequest) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if typ, exists := enrollmentRequestStatusSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for enrollment request")
}

func (m *EnrollmentRequest) ListSelectors() selector.SelectorNameSet {
	keys := make([]selector.SelectorName, 0, len(enrollmentRequestStatusSelectors))
	for sn := range enrollmentRequestStatusSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(keys...)
}

func (m *ResourceSync) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if name == resourceSyncRepositoryUIDSelector {
		return &selector.SelectorField{
			Type:      selector.UUID,
			FieldName: "(SELECT r.uid FROM repositories r WHERE r.org_id = resource_syncs.org_id AND r.name = resource_syncs.spec->>'repository' AND r.deleted_at IS NULL)",
		}, nil
	}
	if typ, exists := resourceSyncSpecSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for resource sync")
}

func (m *ResourceSync) ListSelectors() selector.SelectorNameSet {
	keys := make([]selector.SelectorName, 0, len(resourceSyncSpecSelectors))
	for sn := range resourceSyncSpecSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(resourceSyncRepositoryUIDSelector).Add(keys...)
}

func (m *Repository) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if typ, exists := repositorySpecSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	// Also check OCI-specific selectors
	if typ, exists := ociRepositorySpecSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for repository")
}

func (m *Repository) ListSelectors() selector.SelectorNameSet {
	// Combine both common and OCI-specific selectors
	keys := make([]selector.SelectorName, 0, len(repositorySpecSelectors)+len(ociRepositorySpecSelectors))
	for sn := range repositorySpecSelectors {
		keys = append(keys, sn)
	}
	for sn := range ociRepositorySpecSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(keys...)
}

func (m *CertificateSigningRequest) ResolveSelector(name selector.SelectorName) (*selector.SelectorField, error) {
	if typ, exists := certificateSigningRequestStatusSelectors[name]; exists {
		return makeJSONBSelectorField(name, typ)
	}
	return nil, fmt.Errorf("unable to resolve selector for certificate signing request")
}

func (m *CertificateSigningRequest) ListSelectors() selector.SelectorNameSet {
	keys := make([]selector.SelectorName, 0, len(certificateSigningRequestStatusSelectors))
	for sn := range certificateSigningRequestStatusSelectors {
		keys = append(keys, sn)
	}
	return selector.NewSelectorFieldNameSet().Add(keys...)
}

func makeJSONBSelectorField(selectorName selector.SelectorName, selectorType selector.SelectorType) (*selector.SelectorField, error) {
	selectorStr := selectorName.String()
	if len(selectorStr) == 0 {
		return nil, fmt.Errorf("jsonb selector name cannot be empty")
	}

	var params strings.Builder
	parts := strings.Split(selectorStr, ".")
	params.WriteString(parts[0])

	lastIndex := len(parts[1:]) - 1
	for i, part := range parts[1:] {
		if i == lastIndex && selectorType != selector.Jsonb {
			params.WriteString(" ->> '")
		} else {
			params.WriteString(" -> '")
		}
		params.WriteString(part)
		params.WriteString("'")
	}

	return &selector.SelectorField{
		Type:      selectorType,
		FieldName: params.String(),
		FieldType: "jsonb",
	}, nil
}
