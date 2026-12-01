package workerserver

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	"github.com/stretchr/testify/require"
)

func TestEnrollmentPolicyMatcher(t *testing.T) {
	matcher, err := newEnrollmentPolicyMatcher()
	require.NoError(t, err)
	for _, scenario := range []struct {
		name        string
		expressions []string
		matches     []int
		wantErr     error
	}{
		{name: "When no expression passes it should return no matches", expressions: []string{"false", "false"}},
		{name: "When one expression passes it should return its index", expressions: []string{"false", "true"}, matches: []int{1}},
		{name: "When multiple expressions pass it should return all indexes", expressions: []string{"true", "false", "true"}, matches: []int{0, 2}},
		{name: "When one expression passes and another cannot evaluate it should discard the match", expressions: []string{"true", "systemInfo.productSerial == 'fixture'"}, wantErr: enrollmentpolicy.ErrEvaluation},
		{name: "When one expression passes and another cannot compile it should discard the match", expressions: []string{"true", "42"}, wantErr: enrollmentpolicy.ErrEvaluation},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			candidates := make([]domain.EnrollmentApprovalPolicy, len(scenario.expressions))
			for index, expression := range scenario.expressions {
				candidates[index].Spec.MatchExpression = expression
			}
			matches, err := matcher.Match(t.Context(), domain.EnrollmentRequestSpec{}, candidates)
			require.ErrorIs(t, err, scenario.wantErr)
			require.Equal(t, scenario.matches, matches)
		})
	}
}

func TestEnrollmentPolicyMatcherCandidateLimit(t *testing.T) {
	matcher, err := newEnrollmentPolicyMatcher()
	require.NoError(t, err)
	candidates := make([]domain.EnrollmentApprovalPolicy, enrollmentpolicy.MaxCandidates+1)
	for index := range candidates {
		candidates[index].Spec.MatchExpression = "false"
	}
	candidates[enrollmentpolicy.MaxCandidates-1].Spec.MatchExpression = "true"
	matches, err := matcher.Match(t.Context(), domain.EnrollmentRequestSpec{}, candidates[:enrollmentpolicy.MaxCandidates])
	require.NoError(t, err)
	require.Equal(t, []int{enrollmentpolicy.MaxCandidates - 1}, matches)
	matches, err = matcher.Match(t.Context(), domain.EnrollmentRequestSpec{}, candidates)
	require.ErrorIs(t, err, enrollmentpolicy.ErrTooManyCandidates)
	require.Empty(t, matches)
}
