package enrollmentrequest

import (
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestPolicyAdmissionGates(t *testing.T) {
	now := time.Date(2026, time.March, 30, 2, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		name   string
		limit  *int32
		count  int64
		window *int32
		issued *time.Time
		end    time.Time
		reason string
	}{
		{name: "When unlimited it should permit counting", count: 12},
		{name: "When the limit is zero it should not pass", limit: lo.ToPtr(int32(0)), reason: "PolicyApprovalLimitReached"},
		{name: "When the count reaches the limit it should not pass", limit: lo.ToPtr(int32(2)), count: 2, reason: "PolicyApprovalLimitReached"},
		{name: "When issuance is unknown it should not pass", window: lo.ToPtr(int32(1)), reason: "CredentialIssuanceTimeUnavailable"},
		{name: "When issuance is future it should not pass", window: lo.ToPtr(int32(1)), issued: lo.ToPtr(now.Add(time.Minute)), reason: "CredentialIssuanceTimeUnavailable"},
		{name: "When the window expires exactly now it should not pass", window: lo.ToPtr(int32(1)), issued: lo.ToPtr(now.AddDate(0, 0, -1)), reason: "PolicyApprovalWindowExpired"},
		{name: "When the window is open it should report its deadline", window: lo.ToPtr(int32(1)), issued: &now, end: now.AddDate(0, 0, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := &domain.EnrollmentApprovalPolicy{Spec: domain.EnrollmentApprovalPolicySpec{Enabled: true, ApprovalLimit: test.limit, AutoApprovalWindowDays: test.window}, Status: &domain.EnrollmentApprovalPolicyStatus{EnrollmentCount: test.count}}
			credential := &domain.CertificateSigningRequest{Status: &domain.CertificateSigningRequestStatus{IssuedAt: test.issued}}
			end, reason := policyApprovalWindow(policy, credential, now)
			require.Equal(t, test.end, end)
			if reason == "" {
				reason = policyQuotaGate(policy)
			}
			require.Equal(t, test.reason, reason)
		})
	}
}
