package v1beta1

import (
	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// InstanceConverter converts between v1beta1 API types and domain types for instance reporting.
type InstanceConverter interface {
	ParentConnectionFromDomain(*domain.ParentConnection) *apiv1beta1.ParentConnection
}

type instanceConverter struct{}

// NewInstanceConverter creates a new InstanceConverter.
func NewInstanceConverter() InstanceConverter {
	return &instanceConverter{}
}

func (c *instanceConverter) ParentConnectionFromDomain(in *domain.ParentConnection) *apiv1beta1.ParentConnection {
	if in == nil {
		return nil
	}

	out := &apiv1beta1.ParentConnection{
		State:            apiv1beta1.ParentConnectionState(in.State),
		Organizations:    make([]apiv1beta1.ParentConnectionOrganization, 0, len(in.Organizations)),
		RefusedItemCount: int32(in.RefusedItemCount),
		RefusedItems:     make([]apiv1beta1.ParentConnectionRefusedItem, 0, len(in.RefusedItems)),
	}
	if in.InstanceID != "" {
		out.InstanceId = &in.InstanceID
	}
	if in.DisplayName != "" {
		out.DisplayName = &in.DisplayName
	}
	if in.ParentURL != "" {
		out.ParentUrl = &in.ParentURL
	}
	if in.LastReportTime != nil {
		out.LastReportTime = in.LastReportTime
	}
	if in.CertificateExpirationTime != nil {
		out.CertificateExpirationTime = in.CertificateExpirationTime
	}
	if in.LastError != nil {
		out.LastError = &apiv1beta1.ParentConnectionError{
			Time:    in.LastError.Time,
			Reason:  in.LastError.Reason,
			Message: in.LastError.Message,
		}
	}
	for _, organization := range in.Organizations {
		out.Organizations = append(out.Organizations, apiv1beta1.ParentConnectionOrganization{
			Id:          organization.ID,
			DisplayName: organization.DisplayName,
			Status:      organization.Status,
		})
	}
	for _, item := range in.RefusedItems {
		refused := apiv1beta1.ParentConnectionRefusedItem{
			Kind:         item.Kind,
			Name:         item.Name,
			Organization: item.Organization,
			Reason:       item.Reason,
			NextTryTime:  item.NextTryTime,
		}
		if item.InstanceID != "" {
			refused.InstanceId = &item.InstanceID
		}
		out.RefusedItems = append(out.RefusedItems, refused)
	}
	return out
}
