package enrollmentrequest

import (
	"context"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

type policyMatchResult struct {
	matches []int
	err     error
}

func (result policyMatchResult) Match(context.Context, domain.EnrollmentRequestSpec, []domain.EnrollmentApprovalPolicy) ([]int, error) {
	return result.matches, result.err
}

func TestSelectEnrollmentPolicy(t *testing.T) {
	policies := []domain.EnrollmentApprovalPolicy{
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr("second")}},
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr("first")}},
	}
	for _, test := range []struct {
		name     string
		matcher  PolicyMatcher
		selected string
		reason   string
		message  string
	}{
		{name: "When matching is unavailable it should remain pending", reason: "PolicyMatchingUnavailable"},
		{name: "When no policy matches it should remain pending", matcher: policyMatchResult{}, reason: "NoMatchingPolicy"},
		{name: "When one matches it should select it", matcher: policyMatchResult{matches: []int{1}}, selected: "first"},
		{name: "When several match it should sort their names", matcher: policyMatchResult{matches: []int{0, 1}}, reason: "AmbiguousPolicyMatch", message: "Matching policies: first, second"},
		{name: "When one passes and another fails it should remain pending", matcher: policyMatchResult{matches: []int{1}, err: errors.New("private evaluation data")}, reason: "PolicyEvaluationFailed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			selected, reason, message := selectEnrollmentPolicy(t.Context(), test.matcher, policies, domain.EnrollmentRequestSpec{})
			require.Equal(t, test.reason, reason)
			require.Equal(t, test.message, message)
			if test.selected == "" {
				require.Nil(t, selected)
			} else {
				require.Equal(t, test.selected, *selected.Metadata.Name)
			}
		})
	}
}
