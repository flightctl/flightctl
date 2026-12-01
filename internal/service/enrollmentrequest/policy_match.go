package enrollmentrequest

import (
	"context"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
)

// PolicyMatcher returns indexes of matching candidates or an error for the group.
type PolicyMatcher interface {
	Match(context.Context, domain.EnrollmentRequestSpec, []domain.EnrollmentApprovalPolicy) ([]int, error)
}

func WithPolicyMatcher(matcher PolicyMatcher) func(*ServiceHandler) {
	return func(handler *ServiceHandler) { handler.matcher = matcher }
}

func selectEnrollmentPolicy(ctx context.Context, matcher PolicyMatcher, policies []domain.EnrollmentApprovalPolicy, spec domain.EnrollmentRequestSpec) (*domain.EnrollmentApprovalPolicy, string, string) {
	if len(policies) == 0 {
		return nil, "NoMatchingPolicy", ""
	}
	if matcher == nil {
		return nil, "PolicyMatchingUnavailable", ""
	}
	matches, err := matcher.Match(ctx, spec, policies)
	if err != nil {
		return nil, "PolicyEvaluationFailed", ""
	}
	switch len(matches) {
	case 0:
		return nil, "NoMatchingPolicy", ""
	case 1:
		return &policies[matches[0]], "", ""
	default:
		names := make([]string, 0, len(matches))
		for _, index := range matches {
			names = append(names, lo.FromPtr(policies[index].Metadata.Name))
		}
		sort.Strings(names)
		return nil, "AmbiguousPolicyMatch", "Matching policies: " + strings.Join(names, ", ")
	}
}
