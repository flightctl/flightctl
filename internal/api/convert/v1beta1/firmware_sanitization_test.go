package v1beta1

import (
	"encoding/json"
	"net/http"
	"testing"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
)

func ordinaryCondition() apiv1beta1.Condition {
	return apiv1beta1.Condition{
		Type:    apiv1beta1.ConditionTypeDeviceSpecValid,
		Status:  apiv1beta1.ConditionStatusTrue,
		Reason:  "Valid",
		Message: "The device spec is valid.",
	}
}

func firmwareConditions() []apiv1beta1.Condition {
	return []apiv1beta1.Condition{
		ordinaryCondition(),
		{
			Type:    apiv1beta1.ConditionTypeDeviceSpecValid,
			Status:  apiv1beta1.ConditionStatusUnknown,
			Reason:  domain.DeviceSpecValidReasonFirmwareUnsupported,
			Message: "The device is held because device rendering does not support its firmware state.",
		},
		{
			Type:    apiv1beta1.ConditionTypeFleetValid,
			Status:  apiv1beta1.ConditionStatusFalse,
			Reason:  domain.FleetValidReasonFirmwareRenderingUnsupported,
			Message: "The fleet template carries firmware.",
		},
	}
}

func TestDeviceStatusFromDomainOmitsFirmwareStateAndConditions(t *testing.T) {
	status := &domain.DeviceStatus{
		Conditions: firmwareConditions(),
		Firmware:   &domain.FirmwareStatus{BootID: "boot-1"},
	}

	converted := deviceStatusFromDomain(status)

	require.Equal(t, []apiv1beta1.Condition{ordinaryCondition()}, converted.Conditions)
	require.Len(t, status.Conditions, 3, "conversion must not mutate the private status")
	require.NotNil(t, status.Firmware, "conversion must not mutate the private status")
	raw, err := json.Marshal(converted)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "firmware")
}

func TestFleetFromDomainOmitsFirmwareConditions(t *testing.T) {
	fleet := &domain.Fleet{
		Status: &domain.FleetStatus{Conditions: firmwareConditions()},
	}

	converted, err := NewFleetConverter().FromDomainE(fleet)
	require.NoError(t, err)

	require.Equal(t, []apiv1beta1.Condition{ordinaryCondition()}, converted.Status.Conditions)
	require.Len(t, fleet.Status.Conditions, 3, "conversion must not mutate the private fleet")
}

func TestTemplateVersionFromDomainOmitsFirmwareStateAndConditions(t *testing.T) {
	templateVersion := &domain.TemplateVersion{
		Status: &domain.TemplateVersionStatus{
			Conditions: firmwareConditions(),
			Firmware:   &domain.FirmwareSpec{},
		},
	}

	converted, err := NewTemplateVersionConverter().FromDomainE(templateVersion)
	require.NoError(t, err)

	require.Equal(t, []apiv1beta1.Condition{ordinaryCondition()}, converted.Status.Conditions)
	require.Len(t, templateVersion.Status.Conditions, 3, "conversion must not mutate the private template version")
	require.NotNil(t, templateVersion.Status.Firmware, "conversion must not mutate the private template version")
	raw, err := json.Marshal(converted)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "firmware")
}

func TestEnrollmentRequestFromDomainOmitsFirmwareStateAndConditions(t *testing.T) {
	request := &domain.EnrollmentRequest{
		Status: &domain.EnrollmentRequestStatus{Conditions: firmwareConditions()},
		Spec: domain.EnrollmentRequestSpec{
			DeviceStatus: &domain.DeviceStatus{
				Conditions: firmwareConditions(),
				Firmware:   &domain.FirmwareStatus{BootID: "boot-1"},
			},
		},
	}

	converted := NewEnrollmentRequestConverter().FromDomain(request)

	require.Equal(t, []apiv1beta1.Condition{ordinaryCondition()}, converted.Status.Conditions)
	require.Equal(t, []apiv1beta1.Condition{ordinaryCondition()}, converted.Spec.DeviceStatus.Conditions)
	require.Len(t, request.Status.Conditions, 3, "conversion must not mutate the private enrollment request")
	require.Len(t, request.Spec.DeviceStatus.Conditions, 3, "conversion must not mutate the private enrollment status")
	require.NotNil(t, request.Spec.DeviceStatus.Firmware, "conversion must not mutate the private enrollment status")
}

func TestStatusFromDomainSanitizesFirmwareFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		message string
		code    int32
	}{
		{name: "When a firmware attempt is missing it should hide the firmware reason", reason: domain.StatusReasonFirmwareAttemptMissing, message: "firmware-specific details", code: http.StatusBadRequest},
		{name: "When a device firmware hold fails it should hide the firmware reason", reason: domain.DeviceSpecValidReasonFirmwareUnsupported, message: "firmware-specific details", code: http.StatusConflict},
		{name: "When a fleet firmware hold fails it should hide the firmware reason", reason: domain.FleetValidReasonFirmwareRenderingUnsupported, message: "firmware-specific details", code: http.StatusConflict},
		{name: "When an internal firmware reason uses the public rejection text it should still hide the reason", reason: domain.StatusReasonFirmwareAttemptMissing, message: FirmwareRejectionMessage, code: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			converted := NewCommonConverter().StatusFromDomain(domain.Status{
				Code:    tc.code,
				Reason:  tc.reason,
				Message: tc.message,
			})

			require.Equal(t, http.StatusText(int(tc.code)), converted.Reason)
			require.Equal(t, http.StatusText(int(tc.code)), converted.Message)
		})
	}
}

func TestStatusFromDomainPreservesPublicFirmwareRejection(t *testing.T) {
	converted := NewCommonConverter().StatusFromDomain(domain.Status{
		Code:    http.StatusBadRequest,
		Reason:  http.StatusText(http.StatusBadRequest),
		Message: FirmwareRejectionMessage,
	})

	require.Equal(t, http.StatusText(http.StatusBadRequest), converted.Reason)
	require.Equal(t, FirmwareRejectionMessage, converted.Message)
}

func TestStatusFromDomainPreservesResourceNameContainingFirmware(t *testing.T) {
	converted := NewCommonConverter().StatusFromDomain(domain.StatusResourceNotFound("Device", "firmware"))

	require.Equal(t, http.StatusText(http.StatusNotFound), converted.Reason)
	require.Equal(t, `Device of name "firmware" not found`, converted.Message)
}

func TestStatusFromDomainOmitsFirmwareOnlyRecoveryDetails(t *testing.T) {
	converted := NewCommonConverter().StatusFromDomain(domain.Status{
		Code:    http.StatusBadRequest,
		Reason:  domain.StatusReasonFirmwareAttemptMissing,
		Message: "firmware attempt is missing",
		Details: &domain.StatusDetails{Firmware: &domain.FirmwareStatus{BootID: "boot-1"}},
	})

	require.Nil(t, converted.Details)
}

func TestStatusFromDomainPreservesOrdinaryRecoveryDetails(t *testing.T) {
	version := int64(42)
	condition := ordinaryCondition()
	converted := NewCommonConverter().StatusFromDomain(domain.Status{
		Code:    http.StatusConflict,
		Reason:  "Conflict",
		Message: "status version is stale",
		Details: &domain.StatusDetails{
			AgentStatusVersion:       &version,
			EnrollmentHooksCondition: &condition,
		},
	})

	require.Equal(t, "Conflict", converted.Reason)
	require.Equal(t, "status version is stale", converted.Message)
	require.Equal(t, &apiv1beta1.StatusDetails{
		AgentStatusVersion:       &version,
		EnrollmentHooksCondition: &condition,
	}, converted.Details)
}

func firmwareUpdatedEvent(t *testing.T, fields ...domain.ResourceUpdatedDetailsUpdatedFields) domain.Event {
	t.Helper()
	details := &domain.EventDetails{}
	require.NoError(t, details.FromResourceUpdatedDetails(domain.ResourceUpdatedDetails{UpdatedFields: fields}))
	return domain.Event{
		Message:        "Device was updated successfully (spec, status.firmware).",
		Details:        details,
		InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev-a"},
	}
}

func TestEventListFromDomainSanitizesFirmwareUpdates(t *testing.T) {
	mixed := firmwareUpdatedEvent(t, domain.Spec, domain.UpdatedFieldStatusFirmware)
	firmwareOnly := firmwareUpdatedEvent(t, domain.UpdatedFieldStatusFirmware)
	ordinary := firmwareUpdatedEvent(t, domain.Spec)
	ordinary.Message = "Device was updated successfully (spec)."

	converted := NewEventConverter().ListFromDomain(&domain.EventList{Items: []domain.Event{mixed, firmwareOnly, ordinary}})

	require.Len(t, converted.Items, 2)
	require.NotContains(t, converted.Items[0].Message, "firmware")
	require.Equal(t, "Device was updated successfully (spec).", converted.Items[0].Message)
	details, err := converted.Items[0].Details.AsResourceUpdatedDetails()
	require.NoError(t, err)
	require.Equal(t, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, details.UpdatedFields)
	require.Equal(t, ordinary.Message, converted.Items[1].Message)

	sourceDetails, err := mixed.Details.AsResourceUpdatedDetails()
	require.NoError(t, err)
	require.Equal(t, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec, domain.UpdatedFieldStatusFirmware}, sourceDetails.UpdatedFields)
}

func TestEventListFromDomainOmitsFirmwareHoldEvents(t *testing.T) {
	deviceHold := domain.Event{
		Reason:         domain.EventReasonDeviceSpecInvalid,
		Message:        "Device specification is invalid: " + domain.DeviceFirmwareHoldMessage,
		InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev-a"},
	}
	fleetHold := domain.Event{
		Reason:         domain.EventReasonFleetInvalid,
		Message:        "Fleet specification is invalid: " + domain.FleetFirmwareHoldMessage + " repository is missing.",
		InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "fleet-a"},
	}
	ordinaryInvalid := domain.Event{
		Reason:         domain.EventReasonDeviceSpecInvalid,
		Message:        `Device specification is invalid: config "firmware" is invalid.`,
		InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "dev-b"},
	}

	converted := NewEventConverter().ListFromDomain(&domain.EventList{Items: []domain.Event{deviceHold, fleetHold, ordinaryInvalid}})

	require.Len(t, converted.Items, 1)
	require.Equal(t, ordinaryInvalid.Message, converted.Items[0].Message)
}

func TestConfigResourceFromDomainOmitsFirmwareConsumerBinding(t *testing.T) {
	private := decodePrivateConfigResource(t, `{"name":"http:vendor","type":"http","repository":"vendor","url":"https://repo.example.com","consumer":{"type":"firmware","intentDigest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","descriptorDigest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},"httpConfig":{"skipServerVerification":true}}`)

	converted, err := configResourceFromDomain(private)
	require.NoError(t, err)
	raw, err := json.Marshal(converted)
	require.NoError(t, err)

	require.NotContains(t, string(raw), "consumer")
	require.NotContains(t, string(raw), "firmware")
	require.Contains(t, string(raw), `"repository":"vendor"`)
	require.Contains(t, string(raw), `"skipServerVerification":true`)
}
