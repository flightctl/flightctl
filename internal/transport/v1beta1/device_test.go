package transportv1beta1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestGetRenderedDeviceMasksRegistryCredentialsForNonAgent(t *testing.T) {
	const (
		username = "registry-user"
		password = "registry-password"
	)

	registry := maskTestRegistryConfigResource(t, username, password)
	inline := maskTestInlineConfigProvider(t)
	original := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
		Spec: &domain.DeviceSpec{
			Config:          &[]api.ConfigProviderSpec{inline},
			ConfigResources: &[]api.ConfigResource{registry},
		},
	}

	org := uuid.New()
	svc := device.NewMockService(gomock.NewController(t))
	svc.EXPECT().GetRenderedDevice(gomock.Any(), org, "device", domain.GetRenderedDeviceParams{}).
		Return(original, domain.StatusOK())
	handler := &TransportHandler{device: svc, converter: convert.NewConverter()}

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/devices/device/rendered", nil).
		WithContext(util.WithOrganizationID(t.Context(), org))
	handler.GetRenderedDevice(response, request, "device", api.GetRenderedDeviceParams{})

	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), password)

	var rendered api.Device
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &rendered))
	require.NotNil(t, rendered.Spec)
	require.NotNil(t, rendered.Spec.ConfigResources)
	require.Len(t, *rendered.Spec.ConfigResources, 1)

	masked, err := (*rendered.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	require.Len(t, masked.Access, 1)
	require.NotNil(t, masked.Access[0].Authentication)
	auth, err := masked.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, username, auth.Username)
	require.Equal(t, api.MaskedValuePlaceholder, auth.Password)

	require.Equal(t, "registry:registry.example.com", masked.Name)
	require.Equal(t, "registry.example.com", masked.Registry)
	require.Equal(t, api.RegistrySchemeHTTPS, masked.Scheme)
	require.Equal(t, true, *masked.SkipServerVerification)
	require.Equal(t, "", *masked.Access[0].Scope)
	require.Equal(t, []api.RegistryConfigConsumer{{Type: api.Os}}, masked.Access[0].Consumers)
	require.Equal(t, "Y2EtY2VydA==", *masked.CaCrt)

	require.NotNil(t, rendered.Spec.Config)
	require.Equal(t, []api.ConfigProviderSpec{inline}, *rendered.Spec.Config)

	// The response must not mutate the service-owned device.
	originalResource, err := (*original.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	originalAuth, err := originalResource.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, password, originalAuth.Password)
}

func TestMaskRenderedRegistryCredentialsLeavesOtherResourceTypesUntouched(t *testing.T) {
	registry := maskTestRegistryConfigResource(t, "user", "secret")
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

	device := &api.Device{Spec: &api.DeviceSpec{ConfigResources: &[]api.ConfigResource{registry, httpResource}}}
	masked := maskRenderedRegistryCredentials(device)

	require.Len(t, *masked.Spec.ConfigResources, 2)
	maskedRegistry, err := (*masked.Spec.ConfigResources)[0].AsRegistryConfigResource()
	require.NoError(t, err)
	auth, err := maskedRegistry.Access[0].Authentication.AsDockerAuth()
	require.NoError(t, err)
	require.Equal(t, api.MaskedValuePlaceholder, auth.Password)

	maskedHTTP, err := (*masked.Spec.ConfigResources)[1].AsHttpConfigResource()
	require.NoError(t, err)
	require.Equal(t, "https://firmware.example.com", maskedHTTP.Url)
	require.Equal(t, api.HttpConfigResourceConsumerTypeFirmware, maskedHTTP.Consumer.Type)
}

func maskTestRegistryConfigResource(t *testing.T, username, password string) api.ConfigResource {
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

func maskTestInlineConfigProvider(t *testing.T) api.ConfigProviderSpec {
	t.Helper()
	provider := api.ConfigProviderSpec{}
	require.NoError(t, provider.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{
		Inline: []api.FileSpec{{Path: "/etc/example.conf", Content: "secret-authored-content"}},
	}))
	return provider
}
