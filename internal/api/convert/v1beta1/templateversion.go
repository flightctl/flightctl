package v1beta1

import (
	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// TemplateVersionConverter converts between v1beta1 API types and domain types for TemplateVersion resources.
type TemplateVersionConverter interface {
	ToDomain(apiv1beta1.TemplateVersion) domain.TemplateVersion
	FromDomain(*domain.TemplateVersion) *apiv1beta1.TemplateVersion
	ListFromDomain(*domain.TemplateVersionList) *apiv1beta1.TemplateVersionList

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListTemplateVersionsParams) domain.ListTemplateVersionsParams
}

type templateVersionConverter struct{}

// NewTemplateVersionConverter creates a new TemplateVersionConverter.
func NewTemplateVersionConverter() TemplateVersionConverter {
	return &templateVersionConverter{}
}

func (c *templateVersionConverter) ToDomain(tv apiv1beta1.TemplateVersion) domain.TemplateVersion {
	out := domain.TemplateVersion{
		ApiVersion: tv.ApiVersion,
		Kind:       tv.Kind,
		Metadata:   tv.Metadata,
		Spec:       tv.Spec,
	}
	if tv.Status != nil {
		out.Status = &domain.TemplateVersionStatus{
			Applications:    tv.Status.Applications,
			Conditions:      tv.Status.Conditions,
			Config:          tv.Status.Config,
			ConfigResources: configResourcesToDomain(tv.Status.ConfigResources),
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
	return out
}

func (c *templateVersionConverter) FromDomain(tv *domain.TemplateVersion) *apiv1beta1.TemplateVersion {
	if tv == nil {
		return nil
	}
	out := &apiv1beta1.TemplateVersion{
		ApiVersion: tv.ApiVersion,
		Kind:       tv.Kind,
		Metadata:   tv.Metadata,
		Spec:       tv.Spec,
	}
	if tv.Status != nil {
		out.Status = &apiv1beta1.TemplateVersionStatus{
			Applications:    tv.Status.Applications,
			Conditions:      tv.Status.Conditions,
			Config:          tv.Status.Config,
			ConfigResources: configResourcesFromDomain(tv.Status.ConfigResources),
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
	return out
}

func (c *templateVersionConverter) ListFromDomain(l *domain.TemplateVersionList) *apiv1beta1.TemplateVersionList {
	if l == nil {
		return nil
	}
	out := &apiv1beta1.TemplateVersionList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.TemplateVersion, 0, len(l.Items)),
	}
	for i := range l.Items {
		out.Items = append(out.Items, *c.FromDomain(&l.Items[i]))
	}
	return out
}

func (c *templateVersionConverter) ListParamsToDomain(p apiv1beta1.ListTemplateVersionsParams) domain.ListTemplateVersionsParams {
	return p
}
