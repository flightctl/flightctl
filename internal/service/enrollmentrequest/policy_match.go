package enrollmentrequest

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/samber/lo"
)

func (h *ServiceHandler) selectEnrollmentPolicy(ctx context.Context, snapshot *enrollmentstore.AdmissionSnapshot, policies []domain.EnrollmentApprovalPolicy, now time.Time, tpmVerified bool) (*domain.EnrollmentApprovalPolicy, time.Time, string, string) {
	if len(policies) == 0 {
		return nil, time.Time{}, "NoMatchingPolicy", ""
	}
	matches, err := h.matcher.Match(ctx, snapshot.Request.Spec, policies)
	if err != nil {
		return nil, time.Time{}, "PolicyEvaluationFailed", ""
	}
	passing := matches[:0]
	reason := "NoMatchingPolicy"
	var needsFreshProof bool
	var windowEnd time.Time
	for _, index := range matches {
		policy := &policies[index]
		deadline, blocked := policyApprovalWindow(policy, snapshot.Credential, now)
		if blocked == "" && policy.Spec.RequireTPMVerification && !tpmVerified {
			blocked = "TPMVerificationRequired"
			needsFreshProof = snapshot.TPMCredentialDigest == "" && tpmChallengeSucceeded(snapshot.Request)
		}
		if blocked == "" {
			blocked = policyQuotaGate(policy)
		}
		if blocked == "" {
			passing = append(passing, index)
			windowEnd = deadline
		} else if reason == "NoMatchingPolicy" || blocked == "PolicyApprovalLimitReached" {
			reason = blocked
		}
	}
	switch len(passing) {
	case 0:
		if needsFreshProof {
			return nil, time.Time{}, "TPMVerificationRequired", ""
		}
		if reason == "PolicyApprovalLimitReached" {
			return nil, time.Time{}, reason, "auto-approve passed but was not approved due to limit"
		}
		return nil, time.Time{}, reason, ""
	case 1:
		return &policies[passing[0]], windowEnd, "", ""
	default:
		names := make([]string, 0, len(passing))
		for _, index := range passing {
			names = append(names, lo.FromPtr(policies[index].Metadata.Name))
		}
		sort.Strings(names)
		return nil, time.Time{}, "AmbiguousPolicyMatch", "Matching policies: " + strings.Join(names, ", ")
	}
}
