package contextutil

import (
	"context"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/identity"
)

type publicV1Beta1Key struct{}

// WithPublicV1Beta1 marks a request as belonging to the public v1beta1
// management API. That contract does not expose private fields such as
// firmware, so service update logic must preserve their stored values.
func WithPublicV1Beta1(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicV1Beta1Key{}, true)
}

// IsPublicV1Beta1 reports whether the request belongs to the public v1beta1
// management API.
func IsPublicV1Beta1(ctx context.Context) bool {
	public, _ := ctx.Value(publicV1Beta1Key{}).(bool)
	return public
}

// GetMappedIdentityFromContext retrieves mapped identity from context
func GetMappedIdentityFromContext(ctx context.Context) (*identity.MappedIdentity, bool) {
	mappedIdentity, ok := ctx.Value(consts.MappedIdentityCtxKey).(*identity.MappedIdentity)
	return mappedIdentity, ok
}
