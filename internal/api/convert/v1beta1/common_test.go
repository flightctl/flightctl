package v1beta1

import (
	"testing"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestStatusFromDomainOmitsFirmwareRecoveryDetails(t *testing.T) {
	version := int64(42)
	details := &domain.StatusDetails{
		AgentStatusVersion: &version,
		EnrollmentHooksCondition: &apiv1beta1.Condition{
			Type:    apiv1beta1.ConditionTypeDeviceEnrollmentHooks,
			Status:  apiv1beta1.ConditionStatusFalse,
			Reason:  apiv1beta1.EnrollmentHooksReasonPending,
			Message: "pending",
		},
		Firmware: &domain.FirmwareStatus{},
	}

	converted := NewCommonConverter().StatusFromDomain(domain.Status{Details: details})

	require.Equal(t, &apiv1beta1.StatusDetails{
		AgentStatusVersion:       details.AgentStatusVersion,
		EnrollmentHooksCondition: details.EnrollmentHooksCondition,
	}, converted.Details)
}
