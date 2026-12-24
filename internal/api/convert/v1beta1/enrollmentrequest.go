package v1beta1

import (
	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
)

// EnrollmentRequestConverter converts between v1beta1 API types and domain types for EnrollmentRequest resources.
type EnrollmentRequestConverter interface {
	ToDomain(apiv1beta1.EnrollmentRequest) domain.EnrollmentRequest
	FromDomain(*domain.EnrollmentRequest) *apiv1beta1.EnrollmentRequest
	ListFromDomain(*domain.EnrollmentRequestList) *apiv1beta1.EnrollmentRequestList

	// Approval types
	ApprovalToDomain(apiv1beta1.EnrollmentRequestApproval) domain.EnrollmentRequestApproval
	ApprovalStatusFromDomain(*domain.EnrollmentRequestApprovalStatus) *apiv1beta1.EnrollmentRequestApprovalStatus

	// Config types
	ConfigFromDomain(*domain.EnrollmentConfig) *apiv1beta1.EnrollmentConfig

	// Params conversions
	ListParamsToDomain(apiv1beta1.ListEnrollmentRequestsParams) domain.ListEnrollmentRequestsParams
	GetConfigParamsToDomain(apiv1beta1.GetEnrollmentConfigParams) domain.GetEnrollmentConfigParams
}

type enrollmentRequestConverter struct{}

// NewEnrollmentRequestConverter creates a new EnrollmentRequestConverter.
func NewEnrollmentRequestConverter() EnrollmentRequestConverter {
	return &enrollmentRequestConverter{}
}

func (c *enrollmentRequestConverter) ToDomain(er apiv1beta1.EnrollmentRequest) domain.EnrollmentRequest {
	out := domain.EnrollmentRequest{
		ApiVersion: er.ApiVersion,
		Kind:       er.Kind,
		Metadata:   er.Metadata,
		Status:     er.Status,
	}
	out.Spec.Csr = er.Spec.Csr
	out.Spec.DeviceStatus = deviceStatusToDomain(er.Spec.DeviceStatus)
	out.Spec.KnownRenderedVersion = er.Spec.KnownRenderedVersion
	out.Spec.Labels = er.Spec.Labels
	out.Spec.OsMode = er.Spec.OsMode
	out.Spec.PreEnrollment = er.Spec.PreEnrollment
	return out
}

func (c *enrollmentRequestConverter) FromDomain(er *domain.EnrollmentRequest) *apiv1beta1.EnrollmentRequest {
	if er == nil {
		return nil
	}
	out := &apiv1beta1.EnrollmentRequest{
		ApiVersion: er.ApiVersion,
		Kind:       er.Kind,
		Metadata:   er.Metadata,
		Status:     enrollmentRequestStatusFromDomain(er.Status),
	}
	out.Spec.Csr = er.Spec.Csr
	out.Spec.DeviceStatus = deviceStatusFromDomain(er.Spec.DeviceStatus)
	out.Spec.KnownRenderedVersion = er.Spec.KnownRenderedVersion
	out.Spec.Labels = er.Spec.Labels
	out.Spec.OsMode = er.Spec.OsMode
	out.Spec.PreEnrollment = er.Spec.PreEnrollment
	return out
}

func enrollmentRequestStatusFromDomain(in *domain.EnrollmentRequestStatus) *apiv1beta1.EnrollmentRequestStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.Conditions = conditionsFromDomain(in.Conditions)
	return &out
}

func (c *enrollmentRequestConverter) ListFromDomain(l *domain.EnrollmentRequestList) *apiv1beta1.EnrollmentRequestList {
	if l == nil {
		return nil
	}
	out := &apiv1beta1.EnrollmentRequestList{
		ApiVersion: l.ApiVersion,
		Kind:       l.Kind,
		Metadata:   l.Metadata,
		Items:      make([]apiv1beta1.EnrollmentRequest, 0, len(l.Items)),
	}
	for i := range l.Items {
		out.Items = append(out.Items, *c.FromDomain(&l.Items[i]))
	}
	return out
}

func (c *enrollmentRequestConverter) ApprovalToDomain(a apiv1beta1.EnrollmentRequestApproval) domain.EnrollmentRequestApproval {
	return a
}

func (c *enrollmentRequestConverter) ApprovalStatusFromDomain(s *domain.EnrollmentRequestApprovalStatus) *apiv1beta1.EnrollmentRequestApprovalStatus {
	return s
}

func (c *enrollmentRequestConverter) ConfigFromDomain(cfg *domain.EnrollmentConfig) *apiv1beta1.EnrollmentConfig {
	return cfg
}

func (c *enrollmentRequestConverter) ListParamsToDomain(p apiv1beta1.ListEnrollmentRequestsParams) domain.ListEnrollmentRequestsParams {
	return p
}

func (c *enrollmentRequestConverter) GetConfigParamsToDomain(p apiv1beta1.GetEnrollmentConfigParams) domain.GetEnrollmentConfigParams {
	return p
}
