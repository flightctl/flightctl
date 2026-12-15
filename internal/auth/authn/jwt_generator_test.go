package authn

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJWTGenerator_ValidateToken(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	privateJWK, err := jwk.FromRaw(privateKey)
	require.NoError(t, err)
	require.NoError(t, privateJWK.Set(jwk.KeyIDKey, "test-key-id"))

	generator := &JWTGenerator{
		privateKey: privateKey,
		keyID:      "test-key-id",
	}

	now := time.Now()
	validToken, err := jwt.NewBuilder().
		Subject("test-user-id").
		Claim("preferred_username", "testuser").
		IssuedAt(now).
		Expiration(now.Add(time.Hour)).
		Build()
	require.NoError(t, err)

	validTokenBytes, err := jwt.Sign(validToken, jwt.WithKey(jwa.RS256, privateJWK))
	require.NoError(t, err)

	// Create a forged flattened-JSON JWS: a genuinely-signed compact token
	// embedded alongside unsigned attacker-controlled top-level claims.
	validTokenParts := strings.Split(string(validTokenBytes), ".")
	require.Len(t, validTokenParts, 3)
	forgedTokenBytes, err := json.Marshal(map[string]any{
		"protected":          validTokenParts[0],
		"payload":            validTokenParts[1],
		"signature":          validTokenParts[2],
		"aud":                []string{"test-audience"},
		"sub":                "attacker-id",
		"preferred_username": "attacker",
	})
	require.NoError(t, err)

	tests := []struct {
		name          string
		token         string
		expectError   bool
		expectedUID   string
		expectedName  string
		errorContains string
	}{
		{
			name:         "When a token uses compact serialization it should validate",
			token:        string(validTokenBytes),
			expectError:  false,
			expectedUID:  "test-user-id",
			expectedName: "testuser",
		},
		{
			name:          "When a flattened JSON JWS embeds a signed token it should be rejected",
			token:         string(forgedTokenBytes),
			expectError:   true,
			errorContains: "failed to parse JWT token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity, err := generator.ValidateToken(tt.token)

			if tt.expectError {
				require.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
				assert.Nil(t, identity)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, identity)
				assert.Equal(t, tt.expectedUID, identity.GetUID())
				assert.Equal(t, tt.expectedName, identity.GetUsername())
			}
		})
	}
}
