package v1beta1

import (
	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// FleetConverter converts between v1beta1 API types and domain types for Fleet resources.
type FleetConverter interface {
	ToDomain(apiv1beta1.Fleet) domain.Fleet
	FromDomain(*domain.Fleet) *apiv1beta1.Fleet
	ListFromDomain(*domain.FleetList) *apiv1beta1.FleetList

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListFleetsParams) domain.ListFleetsParams
	GetParamsToDomain(apiv1beta1.GetFleetParams) domain.GetFleetParams
}

type fleetConverter struct{}

// NewFleetConverter creates a new FleetConverter.
func NewFleetConverter() FleetConverter {
	return &fleetConverter{}
}

func (c *fleetConverter) ToDomain(f apiv1beta1.Fleet) domain.Fleet {
	out := domain.Fleet{
		ApiVersion: f.ApiVersion,
		Kind:       f.Kind,
		Metadata:   f.Metadata,
		Status:     f.Status,
	}
	out.Spec.RolloutPolicy = f.Spec.RolloutPolicy
	out.Spec.Selector = f.Spec.Selector
	out.Spec.Template.Metadata = f.Spec.Template.Metadata
	out.Spec.Template.Spec = deviceSpecToDomain(f.Spec.Template.Spec)
	return out
}

func (c *fleetConverter) FromDomain(f *domain.Fleet) *apiv1beta1.Fleet {
	if f == nil {
		return nil
	}
	out := &apiv1beta1.Fleet{
		ApiVersion: f.ApiVersion,
		Kind:       f.Kind,
		Metadata:   f.Metadata,
		Status:     f.Status,
	}
	out.Spec.RolloutPolicy = f.Spec.RolloutPolicy
	out.Spec.Selector = f.Spec.Selector
	out.Spec.Template.Metadata = f.Spec.Template.Metadata
	out.Spec.Template.Spec = deviceSpecFromDomain(f.Spec.Template.Spec)
	return out
}

func (c *fleetConverter) ListFromDomain(l *domain.FleetList) *apiv1beta1.FleetList {
	if l == nil {
		return nil
	}
	out := &apiv1beta1.FleetList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.Fleet, 0, len(l.Items)),
	}
	for i := range l.Items {
		out.Items = append(out.Items, *c.FromDomain(&l.Items[i]))
	}
	return out
}

func (c *fleetConverter) ListParamsToDomain(p apiv1beta1.ListFleetsParams) domain.ListFleetsParams {
	return p
}

func (c *fleetConverter) GetParamsToDomain(p apiv1beta1.GetFleetParams) domain.GetFleetParams {
	return p
}
