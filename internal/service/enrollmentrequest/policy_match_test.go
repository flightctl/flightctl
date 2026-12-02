package enrollmentrequest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSelectEnrollmentPolicyCandidateLimit(t *testing.T) {
	matcher, err := enrollmentpolicy.NewMatcher()
	require.NoError(t, err)
	handler := &ServiceHandler{matcher: matcher}
	policies := make([]domain.EnrollmentApprovalPolicy, enrollmentpolicy.MaxCandidates+1)
	for i := range policies {
		policies[i] = domain.EnrollmentApprovalPolicy{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(fmt.Sprintf("policy-%02d", i))},
			Spec: domain.EnrollmentApprovalPolicySpec{
				CertificateName: "credential", Enabled: true, MatchExpression: "true",
			},
		}
	}
	snapshot := &enrollmentstore.AdmissionSnapshot{Request: &domain.EnrollmentRequest{}}

	policy, _, pending := handler.selectEnrollmentPolicy(context.Background(), snapshot, policies, time.Now(), "")

	require.Nil(t, policy)
	require.Equal(t, "PolicyCandidateLimitExceeded", pending.reason)
	require.Contains(t, pending.message, fmt.Sprintf("%d", enrollmentpolicy.MaxCandidates))
}
