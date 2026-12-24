package device

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestGetRenderedDeviceWithRedactedCredentials(t *testing.T) {
	const (
		username = "registry-user"
		password = "registry-password"
	)

	original := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Spec: &domain.DeviceSpec{
			Config:          &[]domain.ConfigProviderSpec{credentialsTestInlineConfig(t)},
			ConfigResources: &[]domain.ConfigResource{credentialsTestRegistryResource(t, username, password)},
		},
	}
	org := uuid.New()
	st, _, svc := newTestHandler()
	_, err := st.device.Create(t.Context(), org, original, nil)
	require.NoError(t, err)

	result, status := GetRenderedDeviceWithRedactedCredentials(t.Context(), svc, org, "device", domain.GetRenderedDeviceParams{})
	require.Equal(t, int32(200), status.Code, status.Message)
	require.NotNil(t, result)
	require.NotNil(t, result.Spec)
	require.NotNil(t, result.Spec.ConfigResources)
	require.Len(t, *result.Spec.ConfigResources, 1)

	redacted, err := (*result.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	require.Len(t, redacted.Access, 1)
	require.NotNil(t, redacted.Access[0].Authentication)
	auth, err := redacted.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, username, auth.Username)
	require.Equal(t, domain.MaskedValuePlaceholder, auth.Password)
	require.Equal(t, "registry:registry.example.com", redacted.Name)
	require.Equal(t, "registry.example.com", redacted.Registry)
	require.Equal(t, "https", string(redacted.Scheme))
	require.Equal(t, true, *redacted.SkipServerVerification)
	require.Equal(t, "", *redacted.Access[0].Scope)
	require.Len(t, redacted.Access[0].Consumers, 1)
	require.Equal(t, "os", string(redacted.Access[0].Consumers[0].Type))
	require.Equal(t, "Y2EtY2VydA==", *redacted.CaCrt)
	require.Equal(t, original.Spec.Config, result.Spec.Config)

	// The redaction must not mutate the stored device.
	stored, err := st.device.get("device")
	require.NoError(t, err)
	storedRegistry, err := (*stored.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	storedAuth, err := storedRegistry.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, password, storedAuth.Password)
}

func TestGetRenderedDeviceWithRedactedCredentialsPassesThroughMissingDevices(t *testing.T) {
	_, _, svc := newTestHandler()
	result, status := GetRenderedDeviceWithRedactedCredentials(t.Context(), svc, uuid.New(), "missing", domain.GetRenderedDeviceParams{})
	require.Nil(t, result)
	require.Equal(t, int32(404), status.Code)
}

func TestGetRenderedDeviceWithRedactedCredentialsFailsClosed(t *testing.T) {
	const password = "registry-password"
	tests := []struct {
		name     string
		resource string
	}{
		{
			name:     "When the registry resource cannot be decoded it should return a generic failure",
			resource: `{"type":"registry","access":"invalid"}`,
		},
		{
			name:     "When the authentication discriminator is invalid it should return a generic failure",
			resource: `{"type":"registry","name":"registry:registry.example.com","registry":"registry.example.com","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{},"consumers":[{"type":"os"}]}]}`,
		},
		{
			name:     "When docker authentication cannot be decoded it should return a generic failure",
			resource: `{"type":"registry","name":"registry:registry.example.com","registry":"registry.example.com","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":123,"password":"` + password + `"},"consumers":[{"type":"os"}]}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resource domain.ConfigResource
			require.NoError(t, resource.UnmarshalJSON([]byte(tt.resource)))
			original := &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
				Spec:     &domain.DeviceSpec{ConfigResources: &[]domain.ConfigResource{resource}},
			}
			org := uuid.New()
			st, _, svc := newTestHandler()
			_, err := st.device.Create(t.Context(), org, original, nil)
			require.NoError(t, err)

			result, status := GetRenderedDeviceWithRedactedCredentials(t.Context(), svc, org, "device", domain.GetRenderedDeviceParams{})
			require.Nil(t, result)
			require.Equal(t, int32(500), status.Code)
			require.NotContains(t, status.Message, password)
		})
	}
}

func credentialsTestRegistryResource(t *testing.T, username, password string) domain.ConfigResource {
	t.Helper()
	var resource domain.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(`{"name":"registry:registry.example.com","type":"registry","registry":"registry.example.com","scheme":"https","skipServerVerification":true,"ca.crt":"Y2EtY2VydA==","access":[{"scope":"","authentication":{"authType":"docker","username":"`+username+`","password":"`+password+`"},"consumers":[{"type":"os"}]}]}`), &resource))
	return resource
}

func credentialsTestInlineConfig(t *testing.T) domain.ConfigProviderSpec {
	t.Helper()
	provider := domain.ConfigProviderSpec{}
	require.NoError(t, provider.FromInlineConfigProviderSpec(domain.InlineConfigProviderSpec{
		Inline: []domain.FileSpec{{Path: "/etc/example.conf", Content: "authored-secret"}},
	}))
	return provider
}
