package enrollmentrequest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	enrollmentstore "github.com/flightctl/flightctl/internal/store/enrollmentrequest"
	"github.com/samber/lo"
)

type pendingAdmission struct {
	reason            string
	message           string
	retryTPMChallenge bool
}

func (h *ServiceHandler) selectEnrollmentPolicy(ctx context.Context, snapshot *enrollmentstore.AdmissionSnapshot, policies []domain.EnrollmentApprovalPolicy, now time.Time, credentialDigest string) (*domain.EnrollmentApprovalPolicy, time.Time, pendingAdmission) {
	if len(policies) == 0 {
		return nil, time.Time{}, pendingAdmission{reason: "NoMatchingPolicy"}
	}
	matches, err := h.matcher.Match(ctx, snapshot.Request.Spec, policies)
	if err != nil {
		if errors.Is(err, enrollmentpolicy.ErrTooManyCandidates) {
			return nil, time.Time{}, pendingAdmission{
				reason:  "PolicyCandidateLimitExceeded",
				message: fmt.Sprintf("More than %d enabled policies are bound to the enrollment certificate; disable or delete policies to enable automatic approval", enrollmentpolicy.MaxCandidates),
			}
		}
		return nil, time.Time{}, pendingAdmission{reason: "PolicyEvaluationFailed"}
	}
	previousProof := tpmChallengeSucceeded(snapshot.Request)
	tpmVerified := previousProof && snapshot.TPMCredentialDigest == credentialDigest
	passing := matches[:0]
	pending := pendingAdmission{reason: "NoMatchingPolicy"}
	var windowEnd time.Time
	for _, index := range matches {
		policy := &policies[index]
		deadline, blocked := policyApprovalWindow(policy, snapshot.Credential, now)
		if blocked == "" {
			blocked = policyQuotaGate(policy)
		}
		if blocked == "" && policy.Spec.RequireTPMVerification && !tpmVerified {
			blocked = "TPMVerificationRequired"
			pending.retryTPMChallenge = previousProof
		}
		if blocked == "" {
			passing = append(passing, index)
			windowEnd = deadline
		} else if pending.reason == "NoMatchingPolicy" || blocked == "PolicyApprovalLimitReached" {
			pending.reason = blocked
		}
	}
	switch len(passing) {
	case 0:
		if pending.retryTPMChallenge {
			pending.reason = "TPMVerificationRequired"
		} else if pending.reason == "PolicyApprovalLimitReached" {
			pending.message = "auto-approve passed but was not approved due to limit"
		}
		return nil, time.Time{}, pending
	case 1:
		return &policies[passing[0]], windowEnd, pendingAdmission{}
	default:
		names := make([]string, 0, len(passing))
		for _, index := range passing {
			names = append(names, lo.FromPtr(policies[index].Metadata.Name))
		}
		sort.Strings(names)
		return nil, time.Time{}, pendingAdmission{reason: "AmbiguousPolicyMatch", message: "Matching policies: " + strings.Join(names, ", ")}
	}
}
