package workerserver

import (
	"context"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/enrollmentpolicy"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
)

type enrollmentPolicyMatcher struct {
	matcher *enrollmentpolicy.Matcher
}

func newEnrollmentPolicyMatcher() (enrollmentrequest.PolicyMatcher, error) {
	matcher, err := enrollmentpolicy.NewMatcher()
	if err != nil {
		return nil, err
	}
	return enrollmentPolicyMatcher{matcher: matcher}, nil
}

func (m enrollmentPolicyMatcher) Match(_ context.Context, spec domain.EnrollmentRequestSpec, candidates []domain.EnrollmentApprovalPolicy) ([]int, error) {
	if len(candidates) > enrollmentpolicy.MaxCandidates {
		return nil, enrollmentpolicy.ErrTooManyCandidates
	}
	compiled := make([]*enrollmentpolicy.Policy, len(candidates))
	for index, candidate := range candidates {
		policy, err := m.matcher.Compile(candidate.Spec.MatchExpression)
		if err == nil {
			compiled[index] = policy
		}
	}
	// The evaluator reports an uncompiled slot as a candidate failure.
	evaluation, err := enrollmentpolicy.Evaluate(spec, compiled)
	if err != nil {
		return nil, err
	}
	if len(evaluation.Failures) > 0 {
		return nil, enrollmentpolicy.ErrEvaluation
	}
	return evaluation.MatchIndexes, nil
}
