package device

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestGetRenderedDeviceConfigResourcesSpecHash(t *testing.T) {
	var secureRegistry, insecureRegistry, httpResource domain.ConfigResource
	require.NoError(t, json.Unmarshal([]byte(`{"type":"registry","name":"registry:example.com","registry":"example.com","scheme":"https","access":[]}`), &secureRegistry))
	require.NoError(t, json.Unmarshal([]byte(`{"type":"registry","name":"registry:example.com","registry":"example.com","scheme":"http","access":[]}`), &insecureRegistry))
	require.NoError(t, json.Unmarshal([]byte(`{"type":"http","name":"http:example","repository":"example","url":"https://example.com/","consumer":{"type":"application"}}`), &httpResource))

	fetchHash := func(t *testing.T, version string, resources []domain.ConfigResource, consoles *[]domain.DeviceConsole) string {
		t.Helper()
		st, _, svc := newTestHandler()
		ctx, orgID := t.Context(), uuid.New()
		_, err := st.device.Create(ctx, orgID, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev"), Annotations: lo.ToPtr(map[string]string{
				domain.DeviceAnnotationRenderedVersion:  version,
				domain.DeviceAnnotationRenderedSpecHash: "authored",
			})},
			Spec: &domain.DeviceSpec{ConfigResources: &resources, Consoles: consoles},
		}, nil)
		require.NoError(t, err)
		result, status := svc.GetRenderedDevice(ctx, orgID, "dev", domain.GetRenderedDeviceParams{})
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		return result.SpecHash()
	}

	original := fetchHash(t, "2", []domain.ConfigResource{secureRegistry}, nil)
	require.NotEqual(t, "authored", original)
	t.Run("When only a console is added it should keep the same hash", func(t *testing.T) {
		consoles := []domain.DeviceConsole{{SessionID: "session"}}
		require.Equal(t, original, fetchHash(t, "3", []domain.ConfigResource{secureRegistry}, &consoles))
	})
	t.Run("When registry transport changes it should change the hash", func(t *testing.T) {
		require.NotEqual(t, original, fetchHash(t, "3", []domain.ConfigResource{insecureRegistry}, nil))
	})
	t.Run("When an HTTP resource is added it should change the hash", func(t *testing.T) {
		require.NotEqual(t, original, fetchHash(t, "3", []domain.ConfigResource{secureRegistry, httpResource}, nil))
		require.NotEqual(t, "authored", fetchHash(t, "3", []domain.ConfigResource{httpResource}, nil))
	})
	t.Run("When config resources are absent it should keep the authored hash", func(t *testing.T) {
		require.Equal(t, "authored", fetchHash(t, "3", nil, nil))
	})
}
