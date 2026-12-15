package device

import (
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestRenderedEndpointDependencies(t *testing.T) {
	previous := []model.OCIEndpointDependency{{Endpoint: "quay.io", Fingerprint: "previous"}}
	updated := []model.OCIEndpointDependency{{Endpoint: "quay.io", Fingerprint: "updated"}}
	empty := []model.OCIEndpointDependency{}
	for _, tc := range []struct {
		name        string
		refs        *[]model.OCIEndpointDependency
		alter       func(*domain.Device)
		config      string
		resources   string
		wantStatus  int32
		statusWrite bool
	}{
		{name: "When the stored payload matches and is not published it should retain the prior rows", refs: &updated},
		{name: "When an unpublished render has an empty endpoint set it should retain the prior rows", refs: &empty},
		{name: "When dependencies were not computed it should leave the endpoint rows unchanged"},
		{name: "When the hash matches but the stored payload differs it should retain the prior rows", refs: &updated, config: "different-config"},
		{name: "When an unchanged render updates status only it should retain the prior rows", refs: &updated, statusWrite: true,
			alter: func(d *domain.Device) { d.Status.Conditions = nil }},
		{name: "When generation changes it should reject the render", refs: &empty, wantStatus: http.StatusConflict,
			alter: func(d *domain.Device) { d.Metadata.Generation = lo.ToPtr(int64(8)) }},
		{name: "When firmware holds the render it should retain the prior rows", refs: &empty,
			alter: func(d *domain.Device) { d.Spec.Firmware = holdTestFirmware() }},
		{name: "When a capability blocks the render it should retain the prior rows", refs: &updated,
			resources: `[{"name":"registry:quay.io"}]`, wantStatus: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, ev, svc := newTestHandler()
			orgID := uuid.New()
			holdTestDevice(t, st, orgID, nil, nil, nil)
			st.device.devices["dev"].Metadata.Generation = lo.ToPtr(int64(7))
			baseline := svc.UpdateRenderedDevice(t.Context(), orgID, "dev", "previous-config", "previous-apps", "", "hash", "os:1", nil, false, nil)
			require.EqualValues(t, http.StatusOK, baseline.Code, baseline.Message)
			writes := st.device.deviceWrites
			ev.created = nil
			st.device.ociEndpointRefs = map[string][]model.OCIEndpointDependency{"dev": previous}
			if tc.alter != nil {
				st.device.beforeMutate = func(int) { tc.alter(st.device.devices["dev"]) }
			}
			config := tc.config
			if config == "" {
				config = "previous-config"
			}
			status := svc.UpdateRenderedDevice(t.Context(), orgID, "dev", config, "previous-apps", tc.resources, "hash", "os:1", nil, false, nil,
				RenderedDeviceOptions{ExpectedGeneration: lo.ToPtr(int64(7)), OCIEndpointDependencies: tc.refs})
			if st.device.devices["dev"].Spec.Firmware != nil {
				require.True(t, IsFirmwareHold(status), status.Message)
			} else if tc.wantStatus != 0 {
				require.Equal(t, tc.wantStatus, status.Code, status.Message)
			} else {
				require.EqualValues(t, http.StatusOK, status.Code, status.Message)
				if tc.statusWrite {
					require.Equal(t, writes+1, st.device.deviceWrites)
				} else {
					require.Empty(t, ev.created)
					require.Equal(t, writes, st.device.deviceWrites)
				}
			}
			require.Equal(t, previous, st.device.ociEndpointRefs["dev"])
			require.Equal(t, "1", st.device.devices["dev"].Version())
			require.Equal(t, "previous-config", st.device.rendered["dev"].Config)
		})
	}
}
