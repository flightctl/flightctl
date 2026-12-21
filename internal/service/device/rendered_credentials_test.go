package device

import (
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestGetRenderedDeviceWithRedactedCredentials(t *testing.T) {
	const (
		username = "registry-user"
		password = "registry-password"
	)

	registry := credentialsTestRegistryResource(t, username, password)
	httpResource := api.ConfigResource{}
	require.NoError(t, httpResource.FromHttpConfigResource(api.HttpConfigResource{
		Name:       "http:firmware",
		Type:       api.HttpConfigResourceTypeHttp,
		Repository: "firmware",
		Url:        "https://firmware.example.com",
		Consumer: api.HttpConfigResourceConsumer{
			Type:             api.HttpConfigResourceConsumerTypeFirmware,
			IntentDigest:     "intent",
			DescriptorDigest: "descriptor",
		},
	}))
	original := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Spec: &domain.DeviceSpec{
			Config:          &[]api.ConfigProviderSpec{credentialsTestInlineConfig(t)},
			ConfigResources: &[]api.ConfigResource{registry, httpResource},
		},
	}

	org := uuid.New()
	svc := NewMockService(gomock.NewController(t))
	svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
		Return(original, domain.StatusOK())

	result, status := GetRenderedDeviceWithRedactedCredentials(t.Context(), svc, org, "device", domain.GetRenderedDeviceParams{})
	require.Equal(t, int32(200), status.Code, status.Message)
	require.NotNil(t, result)
	require.NotNil(t, result.Spec)
	require.NotNil(t, result.Spec.ConfigResources)
	require.Len(t, *result.Spec.ConfigResources, 2)

	redacted, err := (*result.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	require.Len(t, redacted.Access, 1)
	require.NotNil(t, redacted.Access[0].Authentication)
	auth, err := redacted.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, username, auth.Username)
	require.Equal(t, api.MaskedValuePlaceholder, auth.Password)
	require.Equal(t, "registry:registry.example.com", redacted.Name)
	require.Equal(t, "registry.example.com", redacted.Registry)
	require.Equal(t, api.RegistrySchemeHTTPS, redacted.Scheme)
	require.Equal(t, true, *redacted.SkipServerVerification)
	require.Equal(t, "", *redacted.Access[0].Scope)
	require.Equal(t, []api.RegistryConfigConsumer{{Type: api.Os}}, redacted.Access[0].Consumers)
	require.Equal(t, "Y2EtY2VydA==", *redacted.CaCrt)

	unchangedHTTP, err := (*result.Spec.ConfigResources)[1].AsHttpConfigResource()
	require.NoError(t, err)
	require.Equal(t, "https://firmware.example.com", unchangedHTTP.Url)
	require.Equal(t, api.HttpConfigResourceConsumerTypeFirmware, unchangedHTTP.Consumer.Type)
	require.Equal(t, original.Spec.Config, result.Spec.Config)

	// The wrapper must not mutate the service-owned device.
	originalRegistry, err := (*original.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	originalAuth, err := originalRegistry.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, password, originalAuth.Password)
}

func TestGetRenderedDeviceWithRedactedCredentialsPassesThroughEmptyResponses(t *testing.T) {
	org := uuid.New()
	svc := NewMockService(gomock.NewController(t))
	svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
		Return(nil, domain.StatusNoContent())

	result, status := GetRenderedDeviceWithRedactedCredentials(t.Context(), svc, org, "device", domain.GetRenderedDeviceParams{})
	require.Nil(t, result)
	require.Equal(t, int32(204), status.Code)
}

func credentialsTestRegistryResource(t *testing.T, username, password string) api.ConfigResource {
	t.Helper()
	auth := api.OciAuth{}
	require.NoError(t, auth.FromDockerAuth(api.DockerAuth{
		AuthType: api.Docker,
		Username: username,
		Password: password,
	}))
	resource := api.ConfigResource{}
	require.NoError(t, resource.FromRegistryConfigResource(api.RegistryConfigResource{
		Name:                   "registry:registry.example.com",
		Type:                   api.Registry,
		Registry:               "registry.example.com",
		Scheme:                 api.RegistrySchemeHTTPS,
		SkipServerVerification: lo.ToPtr(true),
		CaCrt:                  lo.ToPtr("Y2EtY2VydA=="),
		Access: []api.RegistryConfigAccess{{
			Scope:          lo.ToPtr(""),
			Authentication: &auth,
			Consumers:      []api.RegistryConfigConsumer{{Type: api.Os}},
		}},
	}))
	return resource
}

func credentialsTestInlineConfig(t *testing.T) api.ConfigProviderSpec {
	t.Helper()
	provider := api.ConfigProviderSpec{}
	require.NoError(t, provider.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{
		Inline: []api.FileSpec{{Path: "/etc/example.conf", Content: "authored-secret"}},
	}))
	return provider
}
