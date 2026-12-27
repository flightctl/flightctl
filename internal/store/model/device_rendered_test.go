package model

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestWithholdUnsupportedLiveSpecFields(t *testing.T) {
	capabilities := []domain.AgentCapabilityDefinition{{
		Name: "fixture",
		Supported: func(info *domain.DeviceSystemInfo) bool {
			return info != nil && lo.FromPtr(info.ConfigResourcesSupported)
		},
		WithholdFromSpec: func(spec *domain.DeviceSpec) {
			policy := *spec.UpdatePolicy
			policy.UpdateSchedule = nil
			spec.UpdatePolicy = &policy
		},
	}}
	for _, support := range []struct {
		name   string
		status *JSONField[domain.DeviceStatus]
		kept   bool
	}{
		{name: "unreported"},
		{name: "false", status: MakeJSONField(domain.DeviceStatus{SystemInfo: domain.DeviceSystemInfo{ConfigResourcesSupported: lo.ToPtr(false)}})},
		{name: "true", status: MakeJSONField(domain.DeviceStatus{SystemInfo: domain.DeviceSystemInfo{ConfigResourcesSupported: lo.ToPtr(true)}}), kept: true},
	} {
		t.Run("When support is "+support.name+" it should withhold fields only from unsupported rendered copies", func(t *testing.T) {
			device := &Device{
				Spec:   MakeJSONField(domain.DeviceSpec{UpdatePolicy: &domain.DeviceUpdatePolicySpec{UpdateSchedule: &domain.UpdateSchedule{At: "08:00"}}}),
				Status: support.status,
			}
			spec := device.Spec.Data
			device.withholdUnsupportedLiveSpecFields(&spec, capabilities)
			require.Equal(t, support.kept, spec.UpdatePolicy.UpdateSchedule != nil)
			desired, err := device.ToApiResource()
			require.NoError(t, err)
			require.Equal(t, "08:00", desired.Spec.UpdatePolicy.UpdateSchedule.At)
		})
	}
}

func TestDeviceRenderedConfigResources(t *testing.T) {
	mgr := setupEncryption(t)
	ctx := context.Background()
	const payload = `[{"name":"registry:quay.io","type":"registry","registry":"quay.io","scheme":"https","skipServerVerification":false,"access":[{"scope":"","authentication":{"authType":"docker","username":"device","password":"resource-secret-sentinel"},"consumers":[{"type":"os"}]}]}]`
	for _, tc := range []struct{ name, input string }{
		{"When resources contain credentials it should encrypt and restore them", payload},
		{"When resources are empty it should retain an empty collection", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Device{NamedResource: NamedResource{Annotations: map[string]string{domain.DeviceAnnotationRenderedVersion: "1"}}, Spec: MakeJSONField(domain.DeviceSpec{}), RenderedConfigResources: MakeJSONField(json.RawMessage(tc.input))}
			require.NoError(t, EncryptionHandlers()[domain.DeviceKind](ctx, d, mgr.ProcessEncryption))
			require.NotContains(t, string(d.RenderedConfigResources.Data), "resource-secret-sentinel")
			ordinary, err := d.ToApiResource()
			require.NoError(t, err)
			require.Nil(t, ordinary.Spec.ConfigResources)
			rendered, err := d.ToApiResource(WithRendered(ctx, nil))
			require.NoError(t, err)
			require.NotNil(t, rendered.Spec.ConfigResources)
			data, err := json.Marshal(rendered.Spec.ConfigResources)
			require.NoError(t, err)
			require.JSONEq(t, tc.input, string(data))
			if tc.input == payload {
				require.Contains(t, string(data), `"skipServerVerification":false`)
			}
		})
	}
	for _, payload := range []string{`{"password":"invalid-resource-sentinel"}`, `"enc:v1:missing:invalid"`} {
		t.Run("When stored resources are invalid it should fail without disclosing contents", func(t *testing.T) {
			d := &Device{NamedResource: NamedResource{Annotations: map[string]string{domain.DeviceAnnotationRenderedVersion: "1"}}, RenderedConfigResources: MakeJSONField(json.RawMessage(payload))}
			_, err := d.ToApiResource(WithRendered(ctx, nil))
			require.Error(t, err)
			require.NotContains(t, err.Error(), "invalid-resource-sentinel")
		})
	}
	t.Run("When legacy rows lack resources it should preserve rendered retrieval", func(t *testing.T) {
		d := &Device{NamedResource: NamedResource{Annotations: map[string]string{domain.DeviceAnnotationRenderedVersion: "1"}}}
		rendered, err := d.ToApiResource(WithRendered(ctx, nil))
		require.NoError(t, err)
		require.Nil(t, rendered.Spec.ConfigResources)
	})
}
