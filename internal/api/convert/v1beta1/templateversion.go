package v1beta1

import (
	"fmt"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// TemplateVersionConverter converts between v1beta1 API types and domain types for TemplateVersion resources.
type TemplateVersionConverter interface {
	ToDomain(apiv1beta1.TemplateVersion) domain.TemplateVersion
	FromDomain(*domain.TemplateVersion) *apiv1beta1.TemplateVersion
	ListFromDomain(*domain.TemplateVersionList) *apiv1beta1.TemplateVersionList
	ToDomainE(apiv1beta1.TemplateVersion) (domain.TemplateVersion, error)
	FromDomainE(*domain.TemplateVersion) (*apiv1beta1.TemplateVersion, error)
	ListFromDomainE(*domain.TemplateVersionList) (*apiv1beta1.TemplateVersionList, error)

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListTemplateVersionsParams) domain.ListTemplateVersionsParams
}

type templateVersionConverter struct{}

// NewTemplateVersionConverter creates a new TemplateVersionConverter.
func NewTemplateVersionConverter() TemplateVersionConverter {
	return &templateVersionConverter{}
}

func (c *templateVersionConverter) ToDomain(tv apiv1beta1.TemplateVersion) domain.TemplateVersion {
	out, _ := c.ToDomainE(tv)
	return out
}

func (c *templateVersionConverter) ToDomainE(tv apiv1beta1.TemplateVersion) (domain.TemplateVersion, error) {
	out := domain.TemplateVersion{
		ApiVersion: tv.ApiVersion,
		Kind:       tv.Kind,
		Metadata:   tv.Metadata,
		Spec:       tv.Spec,
	}
	if tv.Status != nil {
		configResources, err := configResourcesToDomain(tv.Status.ConfigResources)
		if err != nil {
			return domain.TemplateVersion{}, err
		}
		out.Status = &domain.TemplateVersionStatus{
			Applications:    tv.Status.Applications,
			Conditions:      tv.Status.Conditions,
			Config:          tv.Status.Config,
			ConfigResources: configResources,
			Consoles:        tv.Status.Consoles,
			Decommissioning: tv.Status.Decommissioning,
			LogSessions:     tv.Status.LogSessions,
			Os:              tv.Status.Os,
			Resources:       tv.Status.Resources,
			Systemd:         tv.Status.Systemd,
			UpdatePolicy:    tv.Status.UpdatePolicy,
			UpdatedAt:       tv.Status.UpdatedAt,
		}
	}
	return out, nil
}

func (c *templateVersionConverter) FromDomain(tv *domain.TemplateVersion) *apiv1beta1.TemplateVersion {
	out, _ := c.FromDomainE(tv)
	return out
}

func (c *templateVersionConverter) FromDomainE(tv *domain.TemplateVersion) (*apiv1beta1.TemplateVersion, error) {
	if tv == nil {
		return nil, nil
	}
	out := &apiv1beta1.TemplateVersion{
		ApiVersion: tv.ApiVersion,
		Kind:       tv.Kind,
		Metadata:   tv.Metadata,
		Spec:       tv.Spec,
	}
	if tv.Status != nil {
		configResources, err := configResourcesFromDomain(tv.Status.ConfigResources)
		if err != nil {
			return nil, err
		}
		out.Status = &apiv1beta1.TemplateVersionStatus{
			Applications:    tv.Status.Applications,
			Conditions:      conditionsFromDomain(tv.Status.Conditions),
			Config:          tv.Status.Config,
			ConfigResources: configResources,
			Consoles:        tv.Status.Consoles,
			Decommissioning: tv.Status.Decommissioning,
			LogSessions:     tv.Status.LogSessions,
			Os:              tv.Status.Os,
			Resources:       tv.Status.Resources,
			Systemd:         tv.Status.Systemd,
			UpdatePolicy:    tv.Status.UpdatePolicy,
			UpdatedAt:       tv.Status.UpdatedAt,
		}
	}
	return out, nil
}

func (c *templateVersionConverter) ListFromDomain(l *domain.TemplateVersionList) *apiv1beta1.TemplateVersionList {
	out, _ := c.ListFromDomainE(l)
	return out
}

func (c *templateVersionConverter) ListFromDomainE(l *domain.TemplateVersionList) (*apiv1beta1.TemplateVersionList, error) {
	if l == nil {
		return nil, nil
	}
	out := &apiv1beta1.TemplateVersionList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.TemplateVersion, 0, len(l.Items)),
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

func (c *templateVersionConverter) ListParamsToDomain(p apiv1beta1.ListTemplateVersionsParams) domain.ListTemplateVersionsParams {
	return p
}
