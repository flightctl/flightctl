package v1beta1

import (
	"fmt"
	"strings"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// EventConverter converts between v1beta1 API types and domain types for Event resources.
type EventConverter interface {
	ListFromDomain(*domain.EventList) *apiv1beta1.EventList

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListEventsParams) domain.ListEventsParams
}

type eventConverter struct{}

// NewEventConverter creates a new EventConverter.
func NewEventConverter() EventConverter {
	return &eventConverter{}
}

func (c *eventConverter) ListFromDomain(l *domain.EventList) *apiv1beta1.EventList {
	if l == nil {
		return nil
	}
	out := &apiv1beta1.EventList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.Event, 0, len(l.Items)),
	}
	for _, item := range l.Items {
		if converted, keep := eventFromDomain(item); keep {
			out.Items = append(out.Items, converted)
		}
	}
	return out
}

func eventFromDomain(in domain.Event) (apiv1beta1.Event, bool) {
	out := in
	if isFirmwareHoldEvent(in) {
		return out, false
	}
	if in.Details == nil {
		return out, true
	}
	details, err := in.Details.AsResourceUpdatedDetails()
	if err != nil || details.DetailType != apiv1beta1.ResourceUpdated {
		return out, true
	}

	fields := make([]apiv1beta1.ResourceUpdatedDetailsUpdatedFields, 0, len(details.UpdatedFields))
	removedFirmware := false
	for _, field := range details.UpdatedFields {
		if field == domain.UpdatedFieldStatusFirmware {
			removedFirmware = true
			continue
		}
		fields = append(fields, field)
	}
	if !removedFirmware {
		return out, true
	}
	if len(fields) == 0 {
		return out, false
	}

	details.UpdatedFields = fields
	publicDetails := &apiv1beta1.EventDetails{}
	if err := publicDetails.FromResourceUpdatedDetails(details); err != nil {
		return out, false
	}
	out.Details = publicDetails
	out.Message = resourceUpdatedMessage(in.InvolvedObject.Kind, fields)
	return out, true
}

// isFirmwareHoldEvent recognizes the events emitted when a device or fleet is
// held because rendering does not support its firmware state. They carry no
// details and their whole message is firmware-specific, so the public
// contract drops them instead of exposing the private feature.
func isFirmwareHoldEvent(in domain.Event) bool {
	switch in.Reason {
	case domain.EventReasonDeviceSpecInvalid:
		return strings.HasPrefix(in.Message, "Device specification is invalid: "+domain.DeviceFirmwareHoldMessage)
	case domain.EventReasonFleetInvalid:
		return strings.HasPrefix(in.Message, "Fleet specification is invalid: "+domain.FleetFirmwareHoldMessage)
	default:
		return false
	}
}

func resourceUpdatedMessage(kind string, fields []apiv1beta1.ResourceUpdatedDetailsUpdatedFields) string {
	if kind == "" {
		kind = "Resource"
	}
	updatedFields := make([]string, 0, len(fields))
	for _, field := range fields {
		updatedFields = append(updatedFields, string(field))
	}
	return fmt.Sprintf("%s was updated successfully (%s).", kind, strings.Join(updatedFields, ", "))
}

func (c *eventConverter) ListParamsToDomain(p apiv1beta1.ListEventsParams) domain.ListEventsParams {
	return p
}
