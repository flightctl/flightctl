package status

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type privateExporterFunc func(context.Context, *domain.DeviceStatus, ...CollectorOpt) error

func (f privateExporterFunc) Status(ctx context.Context, status *domain.DeviceStatus, opts ...CollectorOpt) error {
	return f(ctx, status, opts...)
}

type firmwareManagement struct {
	*client.MockManagement
	updatePrivate func(context.Context, string, domain.Device, ...agentclient.RequestEditorFn) error
}

func (m *firmwareManagement) UpdateDeviceStatusPrivate(ctx context.Context, name string, device domain.Device, rcb ...agentclient.RequestEditorFn) error {
	return m.updatePrivate(ctx, name, device, rcb...)
}

func (m *firmwareManagement) GetRenderedDevicePrivate(context.Context, string, *v1beta1.GetRenderedDeviceParams, ...agentclient.RequestEditorFn) (*domain.Device, int, bool, error) {
	return nil, 0, false, errors.New("not implemented")
}

func newFirmwareManagement(management *client.MockManagement, writes ...func(domain.Device) error) *firmwareManagement {
	return &firmwareManagement{
		MockManagement: management,
		updatePrivate: func(_ context.Context, _ string, device domain.Device, _ ...agentclient.RequestEditorFn) error {
			if len(writes) == 0 {
				return errors.New("unexpected private status write")
			}
			write := writes[0]
			writes = writes[1:]
			return write(device)
		},
	}
}

func enablePrivateStatus(manager *StatusManager) {
	manager.RegisterFirmwareExporter(privateExporterFunc(func(context.Context, *domain.DeviceStatus, ...CollectorOpt) error {
		return nil
	}))
}

func newVersionedManager(t *testing.T, management client.Management, observed *[]int64) *StatusManager {
	t.Helper()
	state := NewVersionState(fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
	return NewManager("device", log.NewPrefixLogger("test"),
		WithStatusVersionState(state),
		WithStatusVersionObserver(func(version int64) {
			*observed = append(*observed, version)
		}),
	)
}

func TestSyncWritesAgentStatusVersion(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)
	manager.RegisterStatusExporter(exporter)

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Os.Image = "image"
			return nil
		}).Times(2)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
			require.Equal(t, lo.ToPtr(int64(4294967297)), d.Status.AgentStatusVersion)
			return nil
		})

	require.NoError(t, manager.Sync(context.Background()))
	require.Equal(t, []int64{4294967297}, observed)
	require.Equal(t, lo.ToPtr(int64(4294967297)), manager.Get(context.Background()).AgentStatusVersion)

	// An unchanged status keeps the accepted version and does not write again.
	require.NoError(t, manager.Sync(context.Background()))
	require.Equal(t, []int64{4294967297}, observed)
}

func TestSyncRetriesStaleStatusVersion(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)
	manager.RegisterStatusExporter(exporter)

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Os.Image = "image"
			return nil
		})
	gomock.InOrder(
		management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
				require.Equal(t, lo.ToPtr(int64(4294967297)), d.Status.AgentStatusVersion)
				return &client.StatusWriteError{
					Err:     client.ErrStaleStatusVersion,
					Details: &domain.StatusDetails{AgentStatusVersion: lo.ToPtr(int64(4294967300))},
				}
			}),
		management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
				require.Equal(t, lo.ToPtr(int64(8589934593)), d.Status.AgentStatusVersion)
				return nil
			}),
	)

	require.NoError(t, manager.Sync(context.Background()))
	require.Equal(t, []int64{8589934593}, observed, "a rejected version must not be observed")
}

func TestSyncBoundsStaleStatusVersionRetries(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)
	manager.RegisterStatusExporter(exporter)

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Os.Image = "image"
			return nil
		})
	versions := []int64{}
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
			versions = append(versions, *d.Status.AgentStatusVersion)
			return client.ErrStaleStatusVersion
		}).Times(3)

	err := manager.Sync(context.Background())
	require.ErrorIs(t, err, deviceerrors.ErrFailedToPushStatus)
	require.ErrorIs(t, err, client.ErrStaleStatusVersion)
	require.Equal(t, []int64{4294967297, 8589934593, 12884901889}, versions)
	require.Empty(t, observed)
}

func TestRecordedEnrollmentHookOutcomeWritesVersionedStatus(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)

	snapshot := &v1beta1.EnrollmentHookSnapshot{}
	manager.device.Status.EnrollmentHooks = &v1beta1.DeviceEnrollmentHooksStatus{Snapshot: snapshot}
	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		Message:    lo.ToPtr("hooks completed successfully"),
		ObservedAt: time.Now().UTC(),
	}

	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
			require.Equal(t, lo.ToPtr(int64(4294967297)), d.Status.AgentStatusVersion)
			require.NotNil(t, d.Status.EnrollmentHooks)
			require.Equal(t, snapshot, d.Status.EnrollmentHooks.Snapshot)
			require.Equal(t, &outcome, d.Status.EnrollmentHooks.Outcome)
			return nil
		})

	require.NoError(t, manager.RecordEnrollmentHookOutcome(outcome))
	_, err := manager.Update(context.Background())
	require.NoError(t, err)
	require.Equal(t, []int64{4294967297}, observed)
	require.Equal(t, &outcome, manager.Get(context.Background()).EnrollmentHooks.Outcome)
}

func TestReportedEnrollmentHookOutcomeRemainsObservedWithoutRedundantWrites(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)

	snapshot := &v1beta1.EnrollmentHookSnapshot{}
	manager.device.Status.EnrollmentHooks = &v1beta1.DeviceEnrollmentHooksStatus{Snapshot: snapshot}
	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		Message:    lo.ToPtr("hooks completed successfully"),
		ObservedAt: time.Now().UTC(),
	}

	gomock.InOrder(
		management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
				require.Equal(t, &outcome, d.Status.EnrollmentHooks.Outcome)
				return nil
			}),
	)
	require.NoError(t, manager.RecordEnrollmentHookOutcome(outcome))
	require.NoError(t, manager.Sync(context.Background()))
	require.Equal(t, &outcome, manager.Get(context.Background()).EnrollmentHooks.Outcome)

	// Acknowledging the outcome does not clear it or cause an idle write.
	require.NoError(t, manager.Sync(context.Background()))

	// A later status change carries the observed outcome and the snapshot.
	manager.device.Status.Os.Image = "changed-image"
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, d v1beta1.Device, _ ...agentclient.RequestEditorFn) error {
			require.NotNil(t, d.Status.EnrollmentHooks)
			require.Equal(t, &outcome, d.Status.EnrollmentHooks.Outcome)
			require.Equal(t, snapshot, d.Status.EnrollmentHooks.Snapshot)
			return nil
		})
	require.NoError(t, manager.Sync(context.Background()))
}

func TestRecordedEnrollmentHookOutcomeRemainsPendingOnFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)

	snapshot := &v1beta1.EnrollmentHookSnapshot{}
	previousOutcome := &v1beta1.EnrollmentHookOutcome{Status: v1beta1.EnrollmentHookOutcomeStatusFailed}
	manager.device.Status.EnrollmentHooks = &v1beta1.DeviceEnrollmentHooksStatus{
		Snapshot: snapshot,
		Outcome:  previousOutcome,
	}

	serverErr := errors.New("server unavailable")
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "device", gomock.Any()).Return(serverErr)

	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, manager.RecordEnrollmentHookOutcome(outcome))
	err := manager.Sync(context.Background())
	require.ErrorIs(t, err, serverErr)
	hooks := manager.Get(context.Background()).EnrollmentHooks
	require.Equal(t, snapshot, hooks.Snapshot)
	require.Equal(t, &outcome, hooks.Outcome)
}

// TestInvalidateLastStatus_CausesNextSyncToPush verifies that when InvalidateLastStatus is called,
// the next Sync pushes status again (UpdateDeviceStatus called twice total). We call InvalidateLastStatus
// ourselves here because this test is about the StatusManager's behavior. The condition under which
// it gets called (GetRenderedDevice returns 200 with ConflictPaused) is tested in spec/publisher_test.go
// (TestDevicePublisher_ConflictPausedCallback).
func TestInvalidateLastStatus_CausesNextSyncToPush(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)
	mockExporter := NewMockExporter(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	mgr.RegisterStatusExporter(mockExporter)

	mockExporter.EXPECT().Status(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
	mockClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).Times(2)

	require.NoError(mgr.Sync(ctx))
	mgr.InvalidateLastStatus()
	require.NoError(mgr.Sync(ctx))
}

func TestUpdateConditionClearsPreviousRollbackOutcome(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := NewManager("test-device", log.NewPrefixLogger("test"))
	manager.SetClient(management)
	outcome := v1beta1.DeviceUpdateContextRollbackFailed
	manager.device.Status.UpdateContext = &outcome
	condition := v1beta1.Condition{
		Type:   v1beta1.ConditionTypeDeviceUpdating,
		Status: v1beta1.ConditionStatusTrue,
		Reason: string(v1beta1.UpdateStatePreparing),
	}
	v1beta1.SetStatusCondition(&manager.device.Status.Conditions, condition)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)

	require.NoError(t, manager.UpdateCondition(context.Background(), condition))
	require.Nil(t, manager.device.Status.UpdateContext)
}

func TestRejectedTerminalRollbackReportRetriesOnSync(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := NewManager("test-device", log.NewPrefixLogger("test"))
	manager.SetClient(management)
	outcome := v1beta1.DeviceUpdateContextRollbackFailed
	manager.device.Status.UpdateContext = &outcome
	condition := v1beta1.Condition{
		Type:    v1beta1.ConditionTypeDeviceUpdating,
		Status:  v1beta1.ConditionStatusFalse,
		Reason:  string(v1beta1.UpdateStateError),
		Message: "Update failed; rollback failed",
	}
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(errors.New("server unavailable"))
	require.Error(t, manager.UpdateCondition(context.Background(), condition))
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)
	require.NoError(t, manager.Sync(context.Background()))
	gotStatus := manager.Get(context.Background())
	require.NotNil(t, gotStatus.UpdateContext)
	require.Equal(t, outcome, *gotStatus.UpdateContext)
	gotCondition := v1beta1.FindStatusCondition(gotStatus.Conditions, v1beta1.ConditionTypeDeviceUpdating)
	require.NotNil(t, gotCondition)
	require.Equal(t, condition.Reason, gotCondition.Reason)
}

// populateRealisticStatus fills a DeviceStatus with realistic data across
// multiple fields: applications, config, OS, system info, resources, summary,
// integrity, and conditions. This ensures diff tests prove that only the
// changed fields appear in PATCH ops.
func populateRealisticStatus(s *v1beta1.DeviceStatus) {
	s.Applications = []v1beta1.DeviceApplicationStatus{
		{Name: "web-server", Status: v1beta1.ApplicationStatusRunning},
		{Name: "monitoring-agent", Status: v1beta1.ApplicationStatusRunning},
		{Name: "log-collector", Status: v1beta1.ApplicationStatusPreparing},
	}
	s.ApplicationsSummary = v1beta1.DeviceApplicationsSummaryStatus{
		Status: v1beta1.ApplicationsSummaryStatusHealthy,
	}
	s.Config = v1beta1.DeviceConfigStatus{
		RenderedVersion: "v42",
	}
	s.Os = v1beta1.DeviceOsStatus{
		Image:       "quay.io/flightctl/rhel-bootc:9.4",
		ImageDigest: "sha256:abc123def456",
	}
	s.SystemInfo = v1beta1.DeviceSystemInfo{
		Architecture:    "aarch64",
		OperatingSystem: "linux",
	}
	s.Resources.Cpu = v1beta1.DeviceResourceStatusHealthy
	s.Resources.Disk = v1beta1.DeviceResourceStatusHealthy
	s.Resources.Memory = v1beta1.DeviceResourceStatusHealthy
	s.Summary.Status = v1beta1.DeviceSummaryStatusOnline
	s.Summary.Info = nil
	s.Integrity = v1beta1.DeviceIntegrityStatus{
		Status: v1beta1.DeviceIntegrityStatusUnknown,
	}
	s.Conditions = []v1beta1.Condition{
		{Type: "Available", Status: "True"},
	}
}

func populateRealisticPrivateStatus(s *domain.DeviceStatus) {
	public := convertv1beta1.DeviceStatusFromDomain(s)
	populateRealisticStatus(public)
	*s = *convertv1beta1.DeviceStatusToDomain(public)
}

func TestUpdateCritical_SingleCPUAlertChange(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)

	// Pre-populate device status with realistic data
	populateRealisticPrivateStatus(mgr.device.Status)

	// Register a critical exporter that only changes CPU resource status
	exporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(exporter)

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Resources.Cpu = v1beta1.DeviceResourceStatusCritical
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			s.Summary.Info = lo.ToPtr("Critical resource alert: CPU")
			return nil
		},
	)

	var capturedPatch v1beta1.PatchRequest
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			capturedPatch = patch
		},
	).Return(nil)

	require.NoError(mgr.UpdateCritical(ctx))

	// Only resources and summary should be in the patch — NOT applications,
	// config, OS, systemInfo, integrity, conditions, etc.
	patchPaths := make(map[string]bool)
	for _, op := range capturedPatch {
		require.Equal(v1beta1.Replace, op.Op, "all ops should be replace")
		patchPaths[op.Path] = true
	}
	require.True(patchPaths["/status/resources"], "patch must include /status/resources")
	require.True(patchPaths["/status/summary"], "patch must include /status/summary")
	require.False(patchPaths["/status/applications"], "applications must NOT be in patch")
	require.False(patchPaths["/status/applicationsSummary"], "applicationsSummary must NOT be in patch")
	require.False(patchPaths["/status/config"], "config must NOT be in patch")
	require.False(patchPaths["/status/os"], "os must NOT be in patch")
	require.False(patchPaths["/status/systemInfo"], "systemInfo must NOT be in patch")
	require.False(patchPaths["/status/integrity"], "integrity must NOT be in patch")
	require.False(patchPaths["/status/conditions"], "conditions must NOT be in patch")
}

func TestUpdateCritical_MultipleAlertChanges(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	populateRealisticPrivateStatus(mgr.device.Status)

	exporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(exporter)

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Resources.Cpu = v1beta1.DeviceResourceStatusCritical
			s.Resources.Memory = v1beta1.DeviceResourceStatusWarning
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			s.Summary.Info = lo.ToPtr("Critical resource alert: CPU, Memory")
			return nil
		},
	)

	var capturedPatch v1beta1.PatchRequest
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			capturedPatch = patch
		},
	).Return(nil)

	require.NoError(mgr.UpdateCritical(ctx))

	patchPaths := make(map[string]bool)
	for _, op := range capturedPatch {
		patchPaths[op.Path] = true
	}
	require.True(patchPaths["/status/resources"], "resources changed")
	require.True(patchPaths["/status/summary"], "summary changed")
	require.False(patchPaths["/status/applications"], "applications unchanged")
	require.False(patchPaths["/status/config"], "config unchanged")
	require.False(patchPaths["/status/os"], "os unchanged")
}

func TestUpdateCritical_NoDiffNoPatch(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	populateRealisticPrivateStatus(mgr.device.Status)

	exporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(exporter)

	// Exporter changes nothing
	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).Return(nil)
	// PatchDeviceStatus must NOT be called

	require.NoError(mgr.UpdateCritical(ctx))
}

func TestUpdateCritical_ResolveAfterFirePushes(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	populateRealisticPrivateStatus(mgr.device.Status)
	// The state the last periodic collect produced: the disk alert is
	// firing at warning severity.
	mgr.device.Status.Resources.Disk = v1beta1.DeviceResourceStatusWarning
	mgr.device.Status.Summary.Status = v1beta1.DeviceSummaryStatusDegraded
	mgr.device.Status.Summary.Info = lo.ToPtr("Degraded resource alert: Disk")

	exporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(exporter)

	// Firing edge: the alert escalates to critical.
	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Resources.Disk = v1beta1.DeviceResourceStatusCritical
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			s.Summary.Info = lo.ToPtr("Critical resource alert: Disk")
			return nil
		},
	)
	var firedPatch v1beta1.PatchRequest
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			firedPatch = patch
		},
	).Return(nil)
	require.NoError(mgr.UpdateCritical(ctx))
	require.NotEmpty(firedPatch, "the firing edge must push")

	// Resolving edge: the alert settles back to the exact state the last
	// periodic collect produced. The periodic collect has not run since, so
	// the in-memory status is unchanged from before the firing edge — the
	// resolve must still push, diffed against what the previous patch left
	// the server holding.
	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Resources.Disk = v1beta1.DeviceResourceStatusWarning
			s.Summary.Status = v1beta1.DeviceSummaryStatusDegraded
			s.Summary.Info = lo.ToPtr("Degraded resource alert: Disk")
			return nil
		},
	)
	var resolvedPatch v1beta1.PatchRequest
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			resolvedPatch = patch
		},
	).Return(nil)
	require.NoError(mgr.UpdateCritical(ctx))
	require.NotEmpty(resolvedPatch, "a resolve edge following a pushed firing edge must also push")
}

func TestUpdateCritical_SummaryChangeOnly(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	populateRealisticPrivateStatus(mgr.device.Status)

	exporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(exporter)

	// Only change summary, not resources
	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Summary.Status = v1beta1.DeviceSummaryStatusDegraded
			s.Summary.Info = lo.ToPtr("Degraded resource alert: Disk")
			return nil
		},
	)

	var capturedPatch v1beta1.PatchRequest
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			capturedPatch = patch
		},
	).Return(nil)

	require.NoError(mgr.UpdateCritical(ctx))

	patchPaths := make(map[string]bool)
	for _, op := range capturedPatch {
		patchPaths[op.Path] = true
	}
	require.True(patchPaths["/status/summary"], "summary should be in patch")
	require.False(patchPaths["/status/resources"], "resources must NOT be in patch — unchanged")
	require.False(patchPaths["/status/applications"], "applications must NOT be in patch")
}

func TestUpdateCritical_NoCriticalExporters(t *testing.T) {
	require := require.New(t)

	deviceName := "test-device"
	ctx := context.Background()

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	require.NoError(mgr.UpdateCritical(ctx))
}

func TestCriticalChangeNotifier(t *testing.T) {
	require := require.New(t)

	ch := make(chan struct{}, 1)
	mgr := NewManager("test-device", log.NewPrefixLogger(""), WithCriticalCh(ch))

	notifier := mgr.CriticalChangeNotifier()
	notifier()

	select {
	case <-ch:
	default:
		t.Fatal("expected signal on critical change channel")
	}

	// Coalescing: multiple calls produce at most one pending signal
	notifier()
	notifier()
	notifier()

	select {
	case <-ch:
	default:
		t.Fatal("expected at least one coalesced signal")
	}
	select {
	case <-ch:
		t.Fatal("expected only one coalesced signal")
	default:
	}

	require.True(true)
}

func TestCriticalChangeNotifier_NoCh(t *testing.T) {
	mgr := NewManager("test-device", log.NewPrefixLogger(""))
	notifier := mgr.CriticalChangeNotifier()
	// Should be a no-op — must not panic
	notifier()
}

func TestDiffStatusToPatch_RealisticOnlyResourcesChanged(t *testing.T) {
	require := require.New(t)

	before := &v1beta1.DeviceStatus{}
	populateRealisticStatus(before)

	after := &v1beta1.DeviceStatus{}
	populateRealisticStatus(after)
	after.Resources.Cpu = v1beta1.DeviceResourceStatusCritical

	ops, err := diffStatusToPatch("/status", before, after)
	require.NoError(err)
	require.Len(ops, 1, "only resources field changed")
	require.Equal("/status/resources", ops[0].Path)
	require.Equal(v1beta1.Replace, ops[0].Op)
}

func TestUpdateCritical_UpdatesLastStatusPreventingRedundantSync(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	deviceName := "test-device"
	ctx := context.Background()
	mockClient := client.NewMockManagement(ctrl)

	mgr := NewManager(deviceName, log.NewPrefixLogger(""))
	mgr.SetClient(mockClient)
	populateRealisticPrivateStatus(mgr.device.Status)

	// Register a regular exporter that reproduces the same state as the
	// critical exporter will set (resource alert). This simulates what
	// happens when the periodic Sync collects the same resource status
	// that was already pushed via PATCH.
	regularExporter := NewMockExporter(ctrl)
	mgr.RegisterStatusExporter(regularExporter)

	criticalExporter := NewMockExporter(ctrl)
	mgr.RegisterCriticalExporter(criticalExporter)

	// Step 1: UpdateCritical — critical exporter sets CPU to Critical
	criticalExporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Resources.Cpu = v1beta1.DeviceResourceStatusCritical
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			s.Summary.Info = lo.ToPtr("Critical resource alert: CPU")
			return nil
		},
	)
	mockClient.EXPECT().PatchDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil)
	require.NoError(mgr.UpdateCritical(ctx))

	// Step 2: Sync — the regular exporter writes the SAME resource/summary
	// state. Because UpdateCritical already updated lastStatus, the Sync
	// should see no diff and NOT call UpdateDeviceStatus.
	regularExporter.EXPECT().Status(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			populateRealisticStatus(s)
			s.Resources.Cpu = v1beta1.DeviceResourceStatusCritical
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			s.Summary.Info = lo.ToPtr("Critical resource alert: CPU")
			return nil
		},
	)
	// UpdateDeviceStatus must NOT be called — lastStatus already matches
	require.NoError(mgr.Sync(ctx))
}

func TestDiffStatusToPatch_NoChanges(t *testing.T) {
	require := require.New(t)

	s := &v1beta1.DeviceStatus{}
	populateRealisticStatus(s)

	ops, err := diffStatusToPatch("/status", s, s)
	require.NoError(err)
	require.Empty(ops, "identical status should produce no ops")
}

func TestCollectOmitsFirmwareWhenReportUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	private := newFirmwareManagement(management, func(device domain.Device) error {
		require.Nil(t, device.Status.Firmware)
		require.Equal(t, "current-image", device.Status.Os.Image)
		return nil
	})
	manager := NewManager("device", log.NewPrefixLogger("test"))
	manager.SetClient(private)
	manager.RegisterStatusExporter(exporter)
	manager.RegisterFirmwareExporter(privateExporterFunc(func(_ context.Context, status *domain.DeviceStatus, _ ...CollectorOpt) error {
		status.Firmware = &domain.FirmwareStatus{BootID: "boot"}
		return ErrFirmwareReportUnavailable
	}))

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Os.Image = "current-image"
			return nil
		})

	require.NoError(t, manager.Sync(context.Background()))
	require.Nil(t, manager.lastStatus.Firmware)
}

func TestMissingFirmwareAttemptRetainsStoredAttemptWithoutEligibility(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	state := NewVersionState(fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
	report := &domain.FirmwareStatus{BootID: "boot"}
	stored := &domain.FirmwareStatus{
		BootID:     "older-boot",
		Support:    &domain.FirmwareSupportStatus{Supported: true},
		Attempt:    &domain.FirmwareAttemptStatus{Phase: domain.FirmwareAttemptPhaseStaging},
		Components: []domain.FirmwareComponentStatus{{Name: "system"}},
	}
	private := newFirmwareManagement(management,
		func(device domain.Device) error {
			require.Equal(t, report, device.Status.Firmware)
			return &client.StatusWriteError{
				Err:     client.ErrFirmwareAttemptMissing,
				Details: &domain.StatusDetails{Firmware: stored},
			}
		},
		func(device domain.Device) error {
			require.Nil(t, device.Status.Firmware)
			require.Equal(t, lo.ToPtr(int64(4294967298)), device.Status.AgentStatusVersion)
			return nil
		},
		func(device domain.Device) error {
			require.Equal(t, lo.ToPtr(int64(4294967299)), device.Status.AgentStatusVersion)
			require.Equal(t, "current-image", device.Status.Os.Image)
			require.Nil(t, device.Status.Firmware.Support)
			require.Equal(t, stored.Attempt, device.Status.Firmware.Attempt)
			require.Equal(t, stored.Components, device.Status.Firmware.Components)
			require.Equal(t, report.BootID, device.Status.Firmware.BootID)
			require.Equal(t, report.ObservedAt, device.Status.Firmware.ObservedAt)
			return nil
		},
	)
	manager := NewManager("device", log.NewPrefixLogger("test"), WithStatusVersionState(state))
	manager.SetClient(private)
	enablePrivateStatus(manager)
	manager.device.Status.Os.Image = "current-image"
	manager.lastStatus = &domain.DeviceStatus{Os: v1beta1.DeviceOsStatus{Image: "stale-image"}}
	manager.device.Status.Firmware = report
	require.NoError(t, manager.Sync(context.Background()))
	require.Nil(t, manager.lastStatus.Firmware)

	// The eligibility observation is recorded locally instead of being pushed
	// as a separate cleanup write, so the next regular sync reports it.
	local := manager.GetPrivate(context.Background()).Firmware
	require.NotNil(t, local)
	require.Nil(t, local.Support)
	require.Equal(t, stored.Attempt, local.Attempt)
	require.Equal(t, stored.Components, local.Components)
	require.Equal(t, report.BootID, local.BootID)
	require.Equal(t, report.ObservedAt, local.ObservedAt)

	require.NoError(t, manager.Sync(context.Background()))
}

func TestMissingFirmwareAttemptKeepsStoredEligibilityWhenReportCarriesSupport(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	state := NewVersionState(fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
	report := &domain.FirmwareStatus{
		BootID:  "boot",
		Support: &domain.FirmwareSupportStatus{Supported: true},
	}
	stored := &domain.FirmwareStatus{
		BootID:     "older-boot",
		Support:    &domain.FirmwareSupportStatus{Supported: true},
		Attempt:    &domain.FirmwareAttemptStatus{Phase: domain.FirmwareAttemptPhaseStaging},
		Components: []domain.FirmwareComponentStatus{{Name: "system"}},
	}
	private := newFirmwareManagement(management,
		func(domain.Device) error {
			return &client.StatusWriteError{
				Err:     client.ErrFirmwareAttemptMissing,
				Details: &domain.StatusDetails{Firmware: stored},
			}
		},
		func(device domain.Device) error {
			require.Nil(t, device.Status.Firmware)
			return nil
		},
		func(device domain.Device) error {
			require.Equal(t, lo.ToPtr(int64(4294967299)), device.Status.AgentStatusVersion)
			require.Equal(t, report.Support, device.Status.Firmware.Support)
			require.Equal(t, stored.Attempt, device.Status.Firmware.Attempt)
			require.Equal(t, stored.Components, device.Status.Firmware.Components)
			return nil
		},
	)
	manager := NewManager("device", log.NewPrefixLogger("test"), WithStatusVersionState(state))
	manager.SetClient(private)
	enablePrivateStatus(manager)
	manager.device.Status.Firmware = report
	require.NoError(t, manager.Sync(context.Background()))

	local := manager.GetPrivate(context.Background()).Firmware
	require.NotNil(t, local)
	require.Equal(t, report.Support, local.Support)
	require.Equal(t, stored.Attempt, local.Attempt)
	require.Equal(t, stored.Components, local.Components)

	require.NoError(t, manager.Sync(context.Background()))
}

func TestMissingFirmwareAttemptRetryKeepsObservedOutcome(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	observed := []int64{}
	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		ObservedAt: time.Now().UTC(),
	}
	private := newFirmwareManagement(management,
		func(device domain.Device) error {
			require.NotNil(t, device.Status.Firmware)
			require.Equal(t, &outcome, device.Status.EnrollmentHooks.Outcome)
			return client.ErrFirmwareAttemptMissing
		},
		func(device domain.Device) error {
			require.Nil(t, device.Status.Firmware)
			require.Equal(t, &outcome, device.Status.EnrollmentHooks.Outcome)
			return nil
		},
	)
	manager := newVersionedManager(t, private, &observed)
	manager.SetClient(private)
	enablePrivateStatus(manager)
	manager.device.Status.Firmware = &domain.FirmwareStatus{BootID: "boot"}
	require.NoError(t, manager.RecordEnrollmentHookOutcome(outcome))

	_, err := manager.Update(context.Background())
	require.NoError(t, err)
	require.Equal(t, &outcome, manager.Get(context.Background()).EnrollmentHooks.Outcome)
}

func TestUpdateCriticalOmitsFirmwareWhenReportUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	critical := NewMockExporter(ctrl)
	private := newFirmwareManagement(management, func(device domain.Device) error {
		require.Nil(t, device.Status.Firmware)
		return nil
	})
	manager := NewManager("device", log.NewPrefixLogger("test"))
	manager.SetClient(private)
	manager.RegisterStatusExporter(exporter)
	manager.RegisterCriticalExporter(critical)
	manager.RegisterFirmwareExporter(privateExporterFunc(func(_ context.Context, status *domain.DeviceStatus, _ ...CollectorOpt) error {
		status.Firmware = &domain.FirmwareStatus{BootID: "boot"}
		return ErrFirmwareReportUnavailable
	}))

	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Os.Image = "image"
			return nil
		})
	require.NoError(t, manager.Sync(context.Background()))

	critical.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			return nil
		})
	var captured v1beta1.PatchRequest
	management.EXPECT().PatchDeviceStatus(gomock.Any(), "device", gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			captured = patch
		},
	).Return(nil)

	require.NoError(t, manager.UpdateCritical(context.Background()))
	require.NotEmpty(t, captured)
	for _, op := range captured {
		require.NotContains(t, op.Path, "/status/firmware")
	}
}

func TestUpdateWithPendingOutcomeDoesNotWriteWhenCollectionFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	exporter := NewMockExporter(ctrl)
	observed := []int64{}
	manager := newVersionedManager(t, management, &observed)
	manager.SetClient(management)
	manager.RegisterStatusExporter(exporter)

	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, manager.RecordEnrollmentHookOutcome(outcome))
	exporter.EXPECT().Status(gomock.Any(), gomock.Any()).Return(errors.New("collection failed"))

	_, err := manager.Update(context.Background())
	require.ErrorContains(t, err, "collection failed")
	require.Empty(t, observed)
	require.NotNil(t, manager.Get(context.Background()).EnrollmentHooks.Outcome)
}

func TestUpdateCriticalDoesNotPatchEnrollmentOutcome(t *testing.T) {
	ctrl := gomock.NewController(t)
	management := client.NewMockManagement(ctrl)
	critical := NewMockExporter(ctrl)
	manager := NewManager("device", log.NewPrefixLogger("test"))
	manager.SetClient(management)
	manager.RegisterCriticalExporter(critical)

	snapshot := &v1beta1.EnrollmentHookSnapshot{}
	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		ObservedAt: time.Now().UTC(),
	}
	manager.device.Status.EnrollmentHooks = &v1beta1.DeviceEnrollmentHooksStatus{
		Snapshot: snapshot,
		Outcome:  &outcome,
	}
	manager.lastStatus = &domain.DeviceStatus{
		EnrollmentHooks: &v1beta1.DeviceEnrollmentHooksStatus{
			Snapshot: snapshot,
			Outcome:  &outcome,
		},
	}

	critical.EXPECT().Status(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s *v1beta1.DeviceStatus, _ ...CollectorOpt) error {
			s.Summary.Status = v1beta1.DeviceSummaryStatusError
			return nil
		})
	var captured v1beta1.PatchRequest
	management.EXPECT().PatchDeviceStatus(gomock.Any(), "device", gomock.Any()).Do(
		func(_ context.Context, _ string, patch v1beta1.PatchRequest, _ ...any) {
			captured = patch
		},
	).Return(nil)

	require.NoError(t, manager.UpdateCritical(context.Background()))
	require.NotEmpty(t, captured)
	for _, op := range captured {
		require.NotContains(t, op.Path, "enrollmentHooks")
	}
	require.Equal(t, &outcome, manager.Get(context.Background()).EnrollmentHooks.Outcome)
	require.Equal(t, &outcome, manager.lastStatus.EnrollmentHooks.Outcome)
}
