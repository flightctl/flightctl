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

func (h *ServiceHandler) selectEnrollmentPolicy(ctx context.Context, snapshot *enrollmentstore.AdmissionSnapshot, now time.Time, tpmVerified bool) (*domain.EnrollmentApprovalPolicy, string, string) {
	policies := snapshot.Policies
	if len(policies) == 0 {
		return nil, "NoMatchingPolicy", ""
	}
	if h.matcher == nil {
		return nil, "PolicyMatchingUnavailable", ""
	}
	matches, err := h.matcher.Match(ctx, snapshot.Request.Spec, policies)
	if err != nil {
		return nil, "PolicyEvaluationFailed", ""
	}
	passing := matches[:0]
	reason := "NoMatchingPolicy"
	for _, index := range matches {
		policy := &policies[index]
		blocked := admissionTimeGate(nil, policy, snapshot.Credential, now)
		if blocked == "" && policy.Spec.RequireTPMVerification && !tpmVerified {
			blocked = "TPMVerificationRequired"
		}
		if blocked == "" {
			blocked = policyQuotaGate(policy)
		}
		if blocked == "" {
			passing = append(passing, index)
		} else if reason == "NoMatchingPolicy" || blocked == "PolicyApprovalLimitReached" {
			reason = blocked
		}
	}
	switch len(passing) {
	case 0:
		if reason == "PolicyApprovalLimitReached" {
			return nil, reason, "auto-approve passed but was not approved due to limit"
		}
		return nil, reason, ""
	case 1:
		return &policies[passing[0]], "", ""
	default:
		names := make([]string, 0, len(passing))
		for _, index := range passing {
			names = append(names, lo.FromPtr(policies[index].Metadata.Name))
		}
		sort.Strings(names)
		return nil, "AmbiguousPolicyMatch", "Matching policies: " + strings.Join(names, ", ")
	}
}
