package authn

import "github.com/lestrrat-go/jwx/v2/jwt"

// Restrict JWT parsing to JWS compact serialization. jwx otherwise accepts
// flattened JSON JWS objects as raw JSON JWTs, which allows unsigned
// top-level claims to be mixed with a genuinely signed token.
func init() {
	jwt.Settings(jwt.WithCompactOnly(true))
}
