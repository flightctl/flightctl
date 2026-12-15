package device

import (
	"context"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestUpdateRenderedDeviceCompareUnchangedPayload(t *testing.T) {
	for _, tt := range []struct{ name, hash, config string }{
		{"When the hash and payload match it should keep its version", "hash", "[]"},
		{"When the hash changes but the payload is equivalent it should keep its version", "other-hash", "[ ]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx, orgID := context.Background(), uuid.New()
			ann := map[string]string{domain.DeviceAnnotationRenderedSpecHash: "hash", domain.DeviceAnnotationRenderedVersion: "1"}
			previous := &devicestore.DeviceRendered{Config: "[]", Applications: "[]"}
			status := domain.NewDeviceStatus()
			_, err := st.device.Create(ctx, orgID, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("test-device"), Annotations: &ann},
				Spec:     &domain.DeviceSpec{}, Status: &status,
			}, previous)
			require.NoError(t, err)
			result := svc.UpdateRenderedDevice(ctx, orgID, "test-device", tt.config, "[]", "", tt.hash, "", nil, false, nil,
				RenderedDeviceOptions{CompareRenderedPayload: true})
			require.Equal(t, int32(http.StatusOK), result.Code, result.Message)
			got, err := st.device.Get(ctx, orgID, "test-device")
			require.NoError(t, err)
			require.Equal(t, "1", got.Version())
			require.Equal(t, previous, st.device.rendered["test-device"])
		})
	}
}
