package enrollmentrequest

import (
	"context"

	"github.com/flightctl/flightctl/internal/auth/common"
)

type enrollmentCSRProvider interface {
	// GetEnrollmentCSR returns the name and the UID.
	GetEnrollmentCSR() (name, uid *string)
}

// enrollmentCSRFromContext returns the name and the UID resolved by enrollment authentication.
// Resolution belongs to the authentication boundary, not to Enrollment Request persistence.
func enrollmentCSRFromContext(ctx context.Context) (name, uid *string) {
	identity, err := common.GetIdentity(ctx)
	if err != nil {
		return nil, nil
	}
	provider, ok := identity.(enrollmentCSRProvider)
	if !ok {
		return nil, nil
	}
	return provider.GetEnrollmentCSR()
}
