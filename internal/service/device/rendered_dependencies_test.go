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
		name       string
		refs       *[]model.OCIEndpointDependency
		wantRefs   []model.OCIEndpointDependency
		alter      func(*domain.Device)
		config     string
		resources  string
		wantStatus int32
	}{
		{name: "When the stored payload matches it should refresh the endpoint rows", refs: &updated, wantRefs: updated},
		{name: "When an admitted render has no needs it should clear the endpoint rows", refs: &empty, wantRefs: empty},
		{name: "When dependencies were not computed it should leave the endpoint rows unchanged", wantRefs: previous},
		{name: "When the hash matches but the stored payload differs it should retain the prior rows", refs: &updated, wantRefs: previous, config: "different-config"},
		{name: "When generation changes it should reject the render", refs: &empty, wantRefs: previous, wantStatus: http.StatusConflict,
			alter: func(d *domain.Device) { d.Metadata.Generation = lo.ToPtr(int64(8)) }},
		{name: "When the device joins a fleet it should reject the stale standalone render", refs: &empty, wantRefs: previous, wantStatus: http.StatusConflict,
			alter: func(d *domain.Device) { d.Metadata.Owner = lo.ToPtr("Fleet/new") }},
		{name: "When firmware holds the render it should retain the prior rows", refs: &empty, wantRefs: previous,
			alter: func(d *domain.Device) { d.Spec.Firmware = holdTestFirmware() }},
		{name: "When a capability blocks the render it should retain the prior rows", refs: &updated, wantRefs: previous,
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
				RenderedDeviceOptions{ExpectedGeneration: lo.ToPtr(int64(7)), ExpectedOwner: lo.ToPtr(""), OCIEndpointDependencies: tc.refs})
			if st.device.devices["dev"].Spec.Firmware != nil {
				require.True(t, IsFirmwareHold(status), status.Message)
			} else if tc.wantStatus != 0 {
				require.Equal(t, tc.wantStatus, status.Code, status.Message)
			} else {
				require.EqualValues(t, http.StatusOK, status.Code, status.Message)
				require.Empty(t, ev.created)
				require.Equal(t, writes, st.device.deviceWrites)
			}
			require.Equal(t, tc.wantRefs, st.device.ociEndpointRefs["dev"])
			require.Equal(t, "1", st.device.devices["dev"].Version())
			require.Equal(t, "previous-config", st.device.rendered["dev"].Config)
		})
	}
}
