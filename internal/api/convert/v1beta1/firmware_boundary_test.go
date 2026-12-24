package v1beta1

import (
	"encoding/json"
	"testing"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	ordinaryHTTPOpen = `{"name":"http:vendor","type":"http","repository":"vendor","url":"https://repo.example.com","httpConfig":{"skipServerVerification":true}}`
	ordinaryRegistry = `{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","consumers":[{"type":"os"}]}]}`
)

func decodePublicConfigResource(t *testing.T, raw string) apiv1beta1.ConfigResource {
	t.Helper()
	var resource apiv1beta1.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(raw), &resource))
	return resource
}

func decodePrivateConfigResource(t *testing.T, raw string) domain.ConfigResource {
	t.Helper()
	var resource domain.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(raw), &resource))
	return resource
}

func TestConfigResourcesRoundTripAcrossPrivateBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "When an ordinary HTTP resource crosses the boundary it should be unchanged", raw: ordinaryHTTPOpen},
		{name: "When an ordinary registry resource crosses the boundary it should be unchanged", raw: ordinaryRegistry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			public := decodePublicConfigResource(t, tc.raw)
			private, err := configResourceToDomain(public)
			require.NoError(t, err)

			privateJSON, err := json.Marshal(private)
			require.NoError(t, err)
			require.NotContains(t, string(privateJSON), `"consumer":`)

			restored, err := configResourceFromDomain(private)
			require.NoError(t, err)
			restoredJSON, err := json.Marshal(restored)
			require.NoError(t, err)
			require.JSONEq(t, tc.raw, string(restoredJSON))
		})
	}
}

func TestConfigResourceListsPreserveContentsAndOrder(t *testing.T) {
	public := []apiv1beta1.ConfigResource{
		decodePublicConfigResource(t, ordinaryHTTPOpen),
		decodePublicConfigResource(t, ordinaryRegistry),
	}
	private, err := configResourcesToDomain(&public)
	require.NoError(t, err)
	require.Len(t, *private, 2)

	restored, err := configResourcesFromDomain(private)
	require.NoError(t, err)
	require.Len(t, *restored, 2)

	for i := range public {
		want, err := json.Marshal(public[i])
		require.NoError(t, err)
		got, err := json.Marshal((*restored)[i])
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(got))
	}
}

func TestConfigResourceConversionSurfacesErrors(t *testing.T) {
	t.Run("When a private resource has an unknown type it should return an error", func(t *testing.T) {
		resources := []domain.ConfigResource{
			decodePrivateConfigResource(t, ordinaryRegistry),
			decodePrivateConfigResource(t, `{"type":"unknown","name":"bad"}`),
		}
		converted, err := configResourcesFromDomain(&resources)
		require.Error(t, err)
		require.Nil(t, converted)
		require.Contains(t, err.Error(), "configResources[1]")
	})

	t.Run("When a private HTTP resource is malformed it should return an error", func(t *testing.T) {
		resources := []domain.ConfigResource{
			decodePrivateConfigResource(t, `{"type":"http","name":123}`),
		}
		converted, err := configResourcesFromDomain(&resources)
		require.Error(t, err)
		require.Nil(t, converted)
	})

	t.Run("When a public resource has an unknown type it should return an error", func(t *testing.T) {
		resources := []apiv1beta1.ConfigResource{
			decodePublicConfigResource(t, `{"type":"unknown","name":"bad"}`),
		}
		converted, err := configResourcesToDomain(&resources)
		require.Error(t, err)
		require.Nil(t, converted)
		require.Contains(t, err.Error(), "configResources[0]")
	})
}

func TestDeviceConverterFromDomainReturnsConversionError(t *testing.T) {
	device := &domain.Device{
		Spec: &domain.DeviceSpec{
			ConfigResources: &[]domain.ConfigResource{
				decodePrivateConfigResource(t, ordinaryRegistry),
				decodePrivateConfigResource(t, `{"type":"unknown","name":"bad"}`),
			},
		},
	}
	converted, err := NewDeviceConverter().FromDomainE(device)
	require.Error(t, err)
	require.Nil(t, converted)
}
