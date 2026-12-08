package device

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestCapabilityGateEvaluation(t *testing.T) {
	unsupported := func(*domain.DeviceSystemInfo) bool { return false }
	definitions := []domain.AgentCapabilityDefinition{
		{Name: "application", Description: "workloads", Supported: unsupported},
		{Name: "configuration", Description: "files", Supported: unsupported},
	}
	gates := map[domain.AgentCapability]capabilityGate{
		"application": {
			requires:         func(in gateInput) (bool, error) { return in.Candidate.Applications != "[]", nil },
			withholdRendered: func(candidate *devicestore.DeviceRendered) { candidate.Applications = "[]" },
		},
		"configuration": {
			requires: func(in gateInput) (bool, error) {
				stored, err := in.StoredRendered()
				return stored != nil && stored.Config != "[]", err
			},
			withholdRendered: func(candidate *devicestore.DeviceRendered) { candidate.Config = "[]" },
		},
	}
	input := func(decommissioning bool) gateInput {
		spec := &domain.DeviceSpec{}
		if decommissioning {
			spec.Decommissioning = &domain.DeviceDecommission{}
		}
		return gateInput{
			Device: &domain.Device{Spec: spec}, Candidate: &devicestore.DeviceRendered{Config: "[{}]", Applications: "[{}]"},
			StoredRendered: func() (*devicestore.DeviceRendered, error) { return &devicestore.DeviceRendered{Config: "[{}]"}, nil },
		}
	}
	t.Run("When several requirements are missing it should list them deterministically", func(t *testing.T) {
		in := input(false)
		missing, err := missingCapabilities(in, definitions, gates)
		require.NoError(t, err)
		require.Equal(t, "files, workloads", missing)
		require.Equal(t, "[{}]", in.Candidate.Applications)
	})
	t.Run("When the device is decommissioning it should withhold all missing requirements", func(t *testing.T) {
		in := input(true)
		missing, err := missingCapabilities(in, definitions, gates)
		require.NoError(t, err)
		require.Empty(t, missing)
		require.Equal(t, "[]", in.Candidate.Applications)
		require.Equal(t, "[]", in.Candidate.Config)
	})
	t.Run("When stored content cannot be read it should return the error", func(t *testing.T) {
		in := input(false)
		readErr := errors.New("snapshot unavailable")
		in.StoredRendered = func() (*devicestore.DeviceRendered, error) { return nil, readErr }
		_, err := missingCapabilities(in, definitions, gates)
		require.ErrorIs(t, err, readErr)
	})
}

func TestConfigResourcesCapabilityRequirement(t *testing.T) {
	readErr := errors.New("snapshot unavailable")
	for _, tc := range []struct {
		name, resources string
		decommissioning bool
		stored          *devicestore.DeviceRendered
		readErr         error
		wantRead        bool
		wantMissing     bool
		wantError       bool
	}{
		{name: "no candidate or previous render", wantRead: true},
		{name: "empty candidate and previous resources", resources: "[]", stored: &devicestore.DeviceRendered{ConfigResources: "null"}, wantRead: true},
		{name: "empty candidate text and previous resources", stored: &devicestore.DeviceRendered{ConfigResources: "[{}]"}, wantRead: true, wantMissing: true},
		{name: "an empty candidate array and previous resources", resources: "[]", stored: &devicestore.DeviceRendered{ConfigResources: "[{}]"}, wantRead: true, wantMissing: true},
		{name: "null candidate resources and previous resources", resources: "null", stored: &devicestore.DeviceRendered{ConfigResources: "[{}]"}, wantRead: true, wantMissing: true},
		{name: "a nonempty candidate array", resources: "[{}]", wantMissing: true},
		{name: "HTTP-only candidate resources", resources: `[{"type":"http"}]`, wantRead: true},
		{name: "mixed HTTP and registry candidate resources", resources: `[{"type":"http"},{"type":"registry"}]`, wantMissing: true},
		{name: "remove previously published HTTP-only resources", resources: "[]", stored: &devicestore.DeviceRendered{ConfigResources: `[{"type":"http"}]`}, wantRead: true},
		{name: "replace previously published registry resources with HTTP resources", resources: `[{"type":"http"}]`, stored: &devicestore.DeviceRendered{ConfigResources: `[{"type":"http"},{"type":"registry"}]`}, wantRead: true, wantMissing: true},
		{name: "malformed candidate JSON", resources: "[", wantError: true},
		{name: "a non-array candidate value", resources: "{}", wantError: true},
		{name: "malformed stored JSON", stored: &devicestore.DeviceRendered{ConfigResources: "["}, wantRead: true, wantError: true},
		{name: "an unreadable snapshot", readErr: readErr, wantRead: true, wantError: true},
		{name: "When decommissioning with an empty candidate it should proceed without a stored snapshot", resources: "[]", decommissioning: true, readErr: readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := &domain.Device{}
			if tc.decommissioning {
				device.Spec = &domain.DeviceSpec{Decommissioning: &domain.DeviceDecommission{}}
			}
			read := false
			in := gateInput{
				Device:    device,
				Candidate: &devicestore.DeviceRendered{ConfigResources: tc.resources},
				StoredRendered: func() (*devicestore.DeviceRendered, error) {
					read = true
					return tc.stored, tc.readErr
				},
			}
			missing, err := missingCapabilities(in, domain.AgentCapabilities(), capabilityGates)
			require.Equal(t, tc.wantRead, read)
			if tc.wantError {
				require.Error(t, err)
				if tc.readErr != nil {
					require.ErrorIs(t, err, tc.readErr)
				}
				require.Empty(t, missing)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantMissing, missing != "")
		})
	}
}

func TestOneTimeWindowsCapabilityRequirement(t *testing.T) {
	oneTimeWindows := []domain.OneTimeWindow{{Date: "2030-01-02", StartTime: "03:04", StartGraceDuration: "1h"}}
	for _, tc := range []struct {
		name        string
		oneTime     bool
		supported   *bool
		wantMissing bool
	}{
		{name: "a recurring-only schedule", supported: lo.ToPtr(false)},
		{name: "one-time windows with explicit support", oneTime: true, supported: lo.ToPtr(true)},
		{name: "one-time windows with explicit lack of support", oneTime: true, supported: lo.ToPtr(false), wantMissing: true},
		{name: "one-time windows with omitted support", oneTime: true, wantMissing: true},
	} {
		t.Run("When the device has "+tc.name+" it should gate the rendered write correctly", func(t *testing.T) {
			device := &domain.Device{Spec: &domain.DeviceSpec{UpdatePolicy: &domain.DeviceUpdatePolicySpec{}}}
			if tc.oneTime {
				device.Spec.UpdatePolicy.UpdateSchedule = &domain.UpdateSchedule{OneTimeWindows: &oneTimeWindows}
			} else {
				device.Spec.UpdatePolicy.UpdateSchedule = &domain.UpdateSchedule{At: "0 4 * * 1", StartGraceDuration: "1h"}
			}
			device.Status = &domain.DeviceStatus{SystemInfo: domain.DeviceSystemInfo{OneTimeWindowsEligible: tc.supported}}
			missing, err := missingCapabilities(gateInput{
				Device: device, Candidate: &devicestore.DeviceRendered{},
				StoredRendered: func() (*devicestore.DeviceRendered, error) { return nil, nil },
			}, domain.AgentCapabilities(), capabilityGates)
			require.NoError(t, err)
			if tc.wantMissing {
				require.Equal(t, "one-time maintenance windows", missing)
			} else {
				require.Empty(t, missing)
			}
		})
	}
}

func TestUpdateRenderedDeviceBlocksUnsupportedConfigResources(t *testing.T) {
	for _, support := range []*bool{nil, lo.ToPtr(false)} {
		t.Run("When the agent does not report support it should keep the prior render", func(t *testing.T) {
			st, _, svc := newTestHandler()
			orgID := uuid.New()
			ctx := context.Background()
			status := domain.NewDeviceStatus()
			status.SystemInfo.ConfigResourcesSupported = support
			status.SystemInfo.AgentVersion = "99.0.0"
			invalid := domain.Condition{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse, Reason: "Invalid"}
			status.Conditions = []domain.Condition{invalid}
			previous := &devicestore.DeviceRendered{Config: "[]", Applications: "[]"}
			_, err := st.device.Create(ctx, orgID, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev"), Labels: lo.ToPtr(map[string]string{"configResourcesSupported": "true"}), Annotations: lo.ToPtr(map[string]string{
					domain.DeviceAnnotationRenderedVersion: "1", domain.DeviceAnnotationTemplateVersion: "v2",
				})},
				Spec: &domain.DeviceSpec{}, Status: &status,
			}, previous)
			require.NoError(t, err)
			render := func() domain.Status {
				return svc.UpdateRenderedDevice(ctx, orgID, "dev", "[]", "[]", `[{"name":"registry:example.com"}]`, "desired", "", nil, false, nil)
			}
			require.True(t, IsCapabilityBlocked(render()))
			got, err := st.device.Get(ctx, orgID, "dev")
			require.NoError(t, err)
			require.Equal(t, "1", got.Version())
			require.Equal(t, previous, st.device.rendered["dev"])
			require.Equal(t, "desired", (*got.Metadata.Annotations)[domain.DeviceAnnotationRenderedSpecHash])
			require.Equal(t, "v2", (*got.Metadata.Annotations)[domain.DeviceAnnotationRenderedTemplateVersion])
			condition := domain.FindStatusCondition(got.Status.Conditions, domain.ConditionTypeDeviceAgentCompatible)
			require.NotNil(t, condition)
			require.Equal(t, domain.ConditionStatusFalse, condition.Status)
			require.Contains(t, condition.Message, "registry configuration resources")
			require.Equal(t, invalid, *domain.FindStatusCondition(got.Status.Conditions, invalid.Type))
			writes := st.device.deviceWrites
			require.True(t, IsCapabilityBlocked(render()))
			require.Equal(t, writes, st.device.deviceWrites)
		})
	}
}

func TestUpdateRenderedDeviceCapabilityRecheckDoesNotRepublishUnrelatedContent(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgID := uuid.New()
	status := domain.NewDeviceStatus()
	status.SystemInfo.OneTimeWindowsEligible = lo.ToPtr(true)
	_, err := st.device.Create(ctx, orgID, &domain.Device{
		Metadata: domain.ObjectMeta{
			Name: lo.ToPtr("dev"),
			Annotations: lo.ToPtr(map[string]string{
				domain.DeviceAnnotationRenderedVersion:  "1",
				domain.DeviceAnnotationRenderedSpecHash: "previous",
			}),
		},
		Spec:   &domain.DeviceSpec{},
		Status: &status,
	}, &devicestore.DeviceRendered{Config: "previous", Applications: "[]"})
	require.NoError(t, err)

	result := svc.UpdateRenderedDevice(ctx, orgID, "dev", "new", "[]", "", "current", "", nil, false, nil,
		RenderedDeviceOptions{CapabilityRecheck: true})
	require.Equal(t, int32(http.StatusOK), result.Code)

	device, err := st.device.Get(ctx, orgID, "dev")
	require.NoError(t, err)
	require.Equal(t, "1", device.Version())
	require.Equal(t, &devicestore.DeviceRendered{Config: "previous", Applications: "[]"}, st.device.rendered["dev"])
}
