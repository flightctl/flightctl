package firmware

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	statusmanager "github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestReadinessAssessment(t *testing.T) {
	host := systeminfo.FirmwareHostInfo{
		BootID: "boot", BoardCompatible: []string{"fixture,board", "nvidia,tegra234"},
		Carrier: "carrier", SKU: "sku", OSID: "rhel", OSVersion: "fixture",
		KernelRelease: "kernel", FirmwareBuild: "firmware",
	}
	identity := qualificationIdentity{
		image: "image", bootStack: "boot-stack", security: "security", toolchain: "toolchain",
		trust: "trust", recovery: "recovery", agent: "agent", runner: "runner", rollbackAgent: "rollback-agent",
	}
	updater := api.FirmwareSupportedUpdater{Name: "fixture", Version: "1", BuildDigest: "sha256:package", Protocol: 1, SchemaDigest: "sha256:schema"}
	profile := qualificationProfile{
		name: "fixture", revision: "1", compatible: "fixture,board", host: host,
		identity: identity, updater: updater,
		budgets: qualificationBudgets{10, 1, 8, 2, 1, 1, 2, 20, 1, 1, 1},
	}
	for _, tc := range []struct {
		name         string
		change       func(*systeminfo.FirmwareHostInfo, *qualificationProfile, *qualificationEvidence)
		extraProfile bool
		err          error
		state        ReadinessState
		reason       string
	}{
		{name: "When all evidence matches it should report support without cached code", state: ReadinessSupported},
		{name: "When host evidence is unreadable it should keep the reason safe", err: errors.New("https://user:secret@example.test"), state: ReadinessUnknown, reason: "EvidenceUnavailable"},
		{name: "When board sources disagree it should report unknown", change: func(h *systeminfo.FirmwareHostInfo, _ *qualificationProfile, _ *qualificationEvidence) {
			h.Carrier = "other"
		}, state: ReadinessUnknown, reason: "EvidenceUnavailable"},
		{name: "When trust or recovery differs it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, _ *qualificationProfile, e *qualificationEvidence) {
			e.identity.recovery = ""
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When limits are incompatible it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, _ *qualificationEvidence) {
			p.budgets.itemBytes = 11
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When the updater is no longer approved it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, _ *qualificationProfile, e *qualificationEvidence) {
			e.updaters = nil
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When a positive limit is missing it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			p.budgets.items = 0
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When a limit is negative it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			p.budgets.items = -1
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When a timeout overflows it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			p.budgets.opensslSeconds = math.MaxInt64
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When the snapshot is from a different boot it should report unknown", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			e.bootID = "other"
		}, state: ReadinessUnknown, reason: "EvidenceUnavailable"},
		{name: "When tool or trust identity differs it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			e.identity.toolchain = "other"
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When the agent is not approved it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			e.identity.agent = "other"
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When the runner is not approved it should reject qualification", change: func(_ *systeminfo.FirmwareHostInfo, p *qualificationProfile, e *qualificationEvidence) {
			e.identity.runner = "other"
		}, state: ReadinessUnsupported, reason: "QualificationIncomplete"},
		{name: "When DMI fallback is approved it should qualify", change: func(h *systeminfo.FirmwareHostInfo, p *qualificationProfile, _ *qualificationEvidence) {
			h.BoardCompatible = nil
			p.allowDMIFallback = true
		}, state: ReadinessSupported},
		{name: "When DMI fallback is unapproved it should report unknown", change: func(h *systeminfo.FirmwareHostInfo, _ *qualificationProfile, _ *qualificationEvidence) {
			h.BoardCompatible = nil
		}, state: ReadinessUnknown, reason: "EvidenceUnavailable"},
		{name: "When profiles share a compatible string it should find the exact board", extraProfile: true, state: ReadinessSupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p := host, profile
			e := qualificationEvidence{bootID: host.BootID, identity: identity, updaters: []api.FirmwareSupportedUpdater{updater}}
			if tc.change != nil {
				tc.change(&h, &p, &e)
			}
			m := &ReadinessManager{
				readHost: func(context.Context) (systeminfo.FirmwareHostInfo, error) { return h, tc.err },
				profiles: []qualificationProfile{p},
				evidence: func(context.Context) qualificationEvidence { return e },
			}
			if tc.extraProfile {
				other := p
				other.host.Carrier = "other"
				m.profiles = append([]qualificationProfile{other}, m.profiles...)
			}
			got := m.Assess(context.Background())
			require.Equal(t, tc.state, got.State)
			require.Equal(t, tc.reason, got.Reason)
			require.Equal(t, "boot", got.BootID)
			hold := m.CheckAdmission(context.Background(), nil)
			require.ErrorIs(t, hold, deviceerrors.ErrFirmwareAdmissionHeld)
			require.True(t, deviceerrors.IsRetryable(hold))
			if tc.state != ReadinessSupported {
				require.ErrorContains(t, hold, tc.reason)
			} else {
				require.ErrorContains(t, hold, "FirmwareLifecycleUnavailable")
				target := &api.FirmwareSpec{Profile: p.name, Updater: api.FirmwareUpdaterSpec{Name: updater.Name, Version: updater.Version}}
				require.ErrorContains(t, m.CheckAdmission(context.Background(), target), "FirmwareLifecycleUnavailable")
				target.Updater.Version = "different"
				require.ErrorContains(t, m.CheckAdmission(context.Background(), target), "UnqualifiedFirmwareTarget")
				target.Profile = "different"
				require.ErrorContains(t, m.CheckAdmission(context.Background(), target), "UnqualifiedFirmwareTarget")
			}
			if tc.state == ReadinessSupported {
				require.Equal(t, []api.FirmwareSupportedUpdater{updater}, got.Support.Updaters)
				for _, cached := range []bool{true, false} {
					e.updaters[0].Cached = lo.ToPtr(cached)
					report := m.Assess(context.Background())
					require.Equal(t, ReadinessSupported, report.State)
					require.Equal(t, &cached, report.Support.Updaters[0].Cached)
				}
			}
		})
	}
	t.Run("When the production set is empty it should decline qualification", func(t *testing.T) {
		m := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) { return host, nil }, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
		m.arch = "arm64"
		require.Equal(t, ReadinessUnsupported, m.Assess(context.Background()).State)
	})
}

func TestReadinessStatusWithoutDesiredFirmware(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    systeminfo.FirmwareHostInfo
		support *api.FirmwareSupportStatus
	}{
		{name: "When evidence is incomplete it should report a minimum unknown envelope", host: systeminfo.FirmwareHostInfo{BootID: "boot"}},
		{name: "When the platform is ineligible it should report explicit false",
			host:    systeminfo.FirmwareHostInfo{BootID: "boot", BoardCompatible: []string{"fixture,board"}, Carrier: "carrier", SKU: "sku", OSID: "os", OSVersion: "1", KernelRelease: "kernel", FirmwareBuild: "build"},
			support: &api.FirmwareSupportStatus{ApiVersion: 1, Reason: lo.ToPtr("QualificationIncomplete"), Updaters: []api.FirmwareSupportedUpdater{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) { return tc.host, nil }, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
			m.recoverSequence = newDeviceSequence
			m.arch = "arm64"
			var status api.DeviceStatus
			require.NoError(t, m.Status(context.Background(), &status))
			require.NotNil(t, status.Firmware)
			require.Equal(t, "boot", status.Firmware.BootID)
			require.False(t, status.Firmware.ObservedAt.IsZero())
			require.NotNil(t, status.Firmware.Components)
			require.Empty(t, status.Firmware.Components)
			require.Equal(t, tc.support, status.Firmware.Support)
			require.NoError(t, errors.Join(status.Firmware.Validate()...))
		})
	}
}

func TestReadinessStatusPreservesFirmwareHistory(t *testing.T) {
	bootID := "boot-2"
	m := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) {
		return systeminfo.FirmwareHostInfo{BootID: bootID}, nil
	}, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
	m.recoverSequence = newDeviceSequence
	prior := &api.FirmwareStatus{
		BootID: "boot-1", Support: &api.FirmwareSupportStatus{Supported: true},
		Attempt:    &api.FirmwareAttemptStatus{Id: "attempt"},
		Components: []api.FirmwareComponentStatus{{Name: "system"}},
	}
	m.arch = "arm64"
	report := api.DeviceStatus{Firmware: prior}
	require.NoError(t, m.Status(context.Background(), &report))
	require.Nil(t, report.Firmware.Support)
	require.Equal(t, "boot-2", report.Firmware.BootID)
	require.Equal(t, prior.Attempt, report.Firmware.Attempt)
	require.Equal(t, prior.Components, report.Firmware.Components)
	require.True(t, prior.Support.Supported)
	sameBootReport := report.Firmware
	require.NoError(t, m.Status(context.Background(), &report))
	require.Equal(t, sameBootReport, report.Firmware)
	bootID = ""
	snapshot := report.Firmware
	require.NoError(t, m.Status(context.Background(), &report))
	require.Same(t, snapshot, report.Firmware)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, m.Status(ctx, &report), context.Canceled)
	require.Same(t, snapshot, report.Firmware)
}

func TestReadinessKnownNonOrinArchitecture(t *testing.T) {
	m := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) {
		return systeminfo.FirmwareHostInfo{BootID: "boot"}, nil
	}, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
	m.recoverSequence = newDeviceSequence
	m.arch = "amd64"
	var status api.DeviceStatus
	require.NoError(t, m.Status(context.Background(), &status))
	require.NotNil(t, status.Firmware)
	require.NotNil(t, status.Firmware.Support)
	require.False(t, status.Firmware.Support.Supported)
	require.Equal(t, "UnsupportedArchitecture", *status.Firmware.Support.Reason)
	require.NotNil(t, status.Firmware.ReportSequence)
}

func TestReadinessReportSequenceSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	host := systeminfo.FirmwareHostInfo{BootID: "first-boot"}
	readHost := func(context.Context) (systeminfo.FirmwareHostInfo, error) { return host, nil }

	manager := NewReadinessManager(readHost, rw, dataDir)
	manager.recoverSequence = newDeviceSequence
	var initial api.DeviceStatus
	require.NoError(t, manager.Status(ctx, &initial))
	require.Equal(t, lo.ToPtr(int64(1)), initial.Firmware.ReportSequence)
	require.NoError(t, manager.Status(ctx, &initial))
	require.Equal(t, lo.ToPtr(int64(1)), initial.Firmware.ReportSequence)

	host.BootID = "second-boot"
	manager = NewReadinessManager(readHost, rw, dataDir)
	var rebooted api.DeviceStatus
	require.NoError(t, manager.Status(ctx, &rebooted))
	require.Equal(t, lo.ToPtr(int64(2)), rebooted.Firmware.ReportSequence)

	require.NoError(t, rw.WriteFileDurable(manager.sequencePath, []byte("invalid"), 0o700, 0o600))
	var failed api.DeviceStatus
	require.ErrorContains(t, manager.Status(ctx, &failed), "invalid firmware report sequence")
	require.Nil(t, failed.Firmware)
}

func newDeviceSequence(context.Context, Readiness) (int64, error) {
	return 0, nil
}

func TestFirmwareSequenceFailureDoesNotBlockDeviceStatus(t *testing.T) {
	ctx := context.Background()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	readiness := NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) {
		return systeminfo.FirmwareHostInfo{BootID: "new-boot"}, nil
	}, rw, t.TempDir())
	require.NoError(t, rw.WriteFileDurable(readiness.sequencePath, []byte("invalid"), 0o700, 0o600))

	const name = "device"
	client := client.NewMockManagement(gomock.NewController(t))
	manager := statusmanager.NewManager(name, log.NewPrefixLogger("test"))
	manager.RegisterStatusExporter(readiness)
	manager.SetClient(client)
	attempt := &api.FirmwareAttemptStatus{Id: "attempt"}
	previous := &api.FirmwareStatus{BootID: "old-boot", Attempt: attempt, ReportSequence: lo.ToPtr(int64(7))}
	condition := api.Condition{Type: api.ConditionTypeDeviceUpdating, Status: api.ConditionStatusTrue, Reason: "Preparing"}

	gomock.InOrder(
		client.EXPECT().GetRenderedDevice(gomock.Any(), name, nil).Return(&api.Device{
			Metadata: api.ObjectMeta{ResourceVersion: lo.ToPtr("1")},
		}, http.StatusOK, false, nil),
		client.EXPECT().UpdateDeviceStatus(gomock.Any(), name, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d api.Device, _ ...agentclient.RequestEditorFn) error {
				require.Nil(t, d.Status.Firmware)
				return nil
			}).Times(2),
		client.EXPECT().UpdateDeviceStatus(gomock.Any(), name, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d api.Device, _ ...agentclient.RequestEditorFn) error {
				require.Nil(t, d.Status.Firmware)
				require.NotNil(t, api.FindStatusCondition(d.Status.Conditions, condition.Type))
				return nil
			}),
		client.EXPECT().UpdateDeviceStatus(gomock.Any(), name, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d api.Device, _ ...agentclient.RequestEditorFn) error {
				require.Equal(t, lo.ToPtr(int64(8)), d.Status.Firmware.ReportSequence)
				require.Equal(t, attempt, d.Status.Firmware.Attempt)
				return nil
			}),
	)
	_, err := manager.Update(ctx, func(s *api.DeviceStatus) error {
		s.Firmware = previous
		return nil
	})
	require.NoError(t, err)

	manager.InvalidateLastStatus()
	// Drive the periodic sync path after the local attempt is populated.
	require.NoError(t, manager.Sync(ctx))
	require.NoError(t, manager.UpdateCondition(ctx, condition))
	require.Equal(t, previous, manager.Get(ctx).Firmware)

	require.NoError(t, readiness.persistReportSequence(7))
	require.NoError(t, manager.Sync(ctx))
}
