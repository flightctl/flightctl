package v1beta1

import (
	"fmt"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// DeviceConverter converts between v1beta1 API types and domain types for Device resources.
type DeviceConverter interface {
	// Core resource conversions
	ToDomain(apiv1beta1.Device) domain.Device
	FromDomain(*domain.Device) *apiv1beta1.Device
	ListFromDomain(*domain.DeviceList) *apiv1beta1.DeviceList
	ToDomainE(apiv1beta1.Device) (domain.Device, error)
	FromDomainE(*domain.Device) (*apiv1beta1.Device, error)
	ListFromDomainE(*domain.DeviceList) (*apiv1beta1.DeviceList, error)

	// Operation types
	DecommissionToDomain(apiv1beta1.DeviceDecommission) domain.DeviceDecommission
	ResumeRequestToDomain(apiv1beta1.DeviceResumeRequest) domain.DeviceResumeRequest
	ResumeResponseFromDomain(domain.DeviceResumeResponse) apiv1beta1.DeviceResumeResponse
	LastSeenFromDomain(*domain.DeviceLastSeen) *apiv1beta1.DeviceLastSeen

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListDevicesParams) domain.ListDevicesParams
	GetRenderedParamsToDomain(apiv1beta1.GetRenderedDeviceParams) domain.GetRenderedDeviceParams
}

type deviceConverter struct{}

// NewDeviceConverter creates a new DeviceConverter.
func NewDeviceConverter() DeviceConverter {
	return &deviceConverter{}
}

func (c *deviceConverter) ToDomain(d apiv1beta1.Device) domain.Device {
	out, _ := c.ToDomainE(d)
	return out
}

func (c *deviceConverter) ToDomainE(d apiv1beta1.Device) (domain.Device, error) {
	out := domain.Device{
		ApiVersion: d.ApiVersion,
		Kind:       d.Kind,
		Metadata:   d.Metadata,
	}
	if d.Spec != nil {
		spec, err := deviceSpecToDomain(*d.Spec)
		if err != nil {
			return domain.Device{}, err
		}
		out.Spec = &spec
	}
	out.Status = deviceStatusToDomain(d.Status)
	return out, nil
}

func (c *deviceConverter) FromDomain(d *domain.Device) *apiv1beta1.Device {
	out, _ := c.FromDomainE(d)
	return out
}

func (c *deviceConverter) FromDomainE(d *domain.Device) (*apiv1beta1.Device, error) {
	if d == nil {
		return nil, nil
	}
	out := &apiv1beta1.Device{
		ApiVersion: d.ApiVersion,
		Kind:       d.Kind,
		Metadata:   d.Metadata,
	}
	if d.Spec != nil {
		spec, err := deviceSpecFromDomain(*d.Spec)
		if err != nil {
			return nil, err
		}
		out.Spec = &spec
	}
	out.Status = deviceStatusFromDomain(d.Status)
	return out, nil
}

func (c *deviceConverter) ListFromDomain(l *domain.DeviceList) *apiv1beta1.DeviceList {
	out, _ := c.ListFromDomainE(l)
	return out
}

func (c *deviceConverter) ListFromDomainE(l *domain.DeviceList) (*apiv1beta1.DeviceList, error) {
	if l == nil {
		return nil, nil
	}
	out := &apiv1beta1.DeviceList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Summary:    l.Summary,
		Items:      make([]apiv1beta1.Device, 0, len(l.Items)),
	}
	for i := range l.Items {
		item, err := c.FromDomainE(&l.Items[i])
		if err != nil {
			return nil, fmt.Errorf("items[%d]: %w", i, err)
		}
		out.Items = append(out.Items, *item)
	}
	return out, nil
}

func (c *deviceConverter) DecommissionToDomain(d apiv1beta1.DeviceDecommission) domain.DeviceDecommission {
	return d
}

func (c *deviceConverter) ResumeRequestToDomain(r apiv1beta1.DeviceResumeRequest) domain.DeviceResumeRequest {
	return r
}

func (c *deviceConverter) ResumeResponseFromDomain(r domain.DeviceResumeResponse) apiv1beta1.DeviceResumeResponse {
	return r
}

func (c *deviceConverter) LastSeenFromDomain(l *domain.DeviceLastSeen) *apiv1beta1.DeviceLastSeen {
	return l
}

func (c *deviceConverter) ListParamsToDomain(p apiv1beta1.ListDevicesParams) domain.ListDevicesParams {
	return p
}

func (c *deviceConverter) GetRenderedParamsToDomain(p apiv1beta1.GetRenderedDeviceParams) domain.GetRenderedDeviceParams {
	return p
}
