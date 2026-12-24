package v1beta1

import (
	"fmt"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// FleetConverter converts between v1beta1 API types and domain types for Fleet resources.
type FleetConverter interface {
	ToDomain(apiv1beta1.Fleet) domain.Fleet
	FromDomain(*domain.Fleet) *apiv1beta1.Fleet
	ListFromDomain(*domain.FleetList) *apiv1beta1.FleetList
	ToDomainE(apiv1beta1.Fleet) (domain.Fleet, error)
	FromDomainE(*domain.Fleet) (*apiv1beta1.Fleet, error)
	ListFromDomainE(*domain.FleetList) (*apiv1beta1.FleetList, error)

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
	out, _ := c.ToDomainE(f)
	return out
}

func (c *fleetConverter) ToDomainE(f apiv1beta1.Fleet) (domain.Fleet, error) {
	out := domain.Fleet{
		ApiVersion: f.ApiVersion,
		Kind:       f.Kind,
		Metadata:   f.Metadata,
		Status:     f.Status,
	}
	out.Spec.RolloutPolicy = f.Spec.RolloutPolicy
	out.Spec.Selector = f.Spec.Selector
	out.Spec.Template.Metadata = f.Spec.Template.Metadata
	spec, err := deviceSpecToDomain(f.Spec.Template.Spec)
	if err != nil {
		return domain.Fleet{}, err
	}
	out.Spec.Template.Spec = spec
	return out, nil
}

func (c *fleetConverter) FromDomain(f *domain.Fleet) *apiv1beta1.Fleet {
	out, _ := c.FromDomainE(f)
	return out
}

func (c *fleetConverter) FromDomainE(f *domain.Fleet) (*apiv1beta1.Fleet, error) {
	if f == nil {
		return nil, nil
	}
	out := &apiv1beta1.Fleet{
		ApiVersion: f.ApiVersion,
		Kind:       f.Kind,
		Metadata:   f.Metadata,
		Status:     fleetStatusFromDomain(f.Status),
	}
	out.Spec.RolloutPolicy = f.Spec.RolloutPolicy
	out.Spec.Selector = f.Spec.Selector
	out.Spec.Template.Metadata = f.Spec.Template.Metadata
	spec, err := deviceSpecFromDomain(f.Spec.Template.Spec)
	if err != nil {
		return nil, err
	}
	out.Spec.Template.Spec = spec
	return out, nil
}

func fleetStatusFromDomain(in *domain.FleetStatus) *apiv1beta1.FleetStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.Conditions = conditionsFromDomain(in.Conditions)
	return &out
}

func (c *fleetConverter) ListFromDomain(l *domain.FleetList) *apiv1beta1.FleetList {
	out, _ := c.ListFromDomainE(l)
	return out
}

func (c *fleetConverter) ListFromDomainE(l *domain.FleetList) (*apiv1beta1.FleetList, error) {
	if l == nil {
		return nil, nil
	}
	out := &apiv1beta1.FleetList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.Fleet, 0, len(l.Items)),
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

func (c *fleetConverter) ListParamsToDomain(p apiv1beta1.ListFleetsParams) domain.ListFleetsParams {
	return p
}

func (c *fleetConverter) GetParamsToDomain(p apiv1beta1.GetFleetParams) domain.GetFleetParams {
	return p
}
