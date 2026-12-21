package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/hook"
	"github.com/flightctl/flightctl/internal/agent/device/lifecycle"
	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/flightctl/flightctl/internal/agent/identity"
	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/util"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/util/wait"
)

var errTestOSStatusRead = errors.New("temporary OS status read failure")

func TestInitialization(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	config := config.NewDefault()
	config.Service.CertStore = tmpDir

	testCases := []struct {
		name       string
		setupMocks func(
			mockStatusManager *status.MockManager,
			mockSpecManager *spec.MockManager,
			mockReadWriter *fileio.MockReadWriter,
			mockHookManager *hook.MockManager,
			mockEnrollmentClient *client.MockEnrollment,
			mockSystemInfoManager *systeminfo.MockManager,
			mockLifecycleInitializer *lifecycle.MockInitializer,
			mockExecutor *executer.MockExecuter,
			mockIdentityProvider *identity.MockProvider,
			mockManagement *client.MockManagement,
		)
		expectedError error
	}{
		{
			name: "initialization enrolled no OS upgrade",
			setupMocks: func(
				mockStatusManager *status.MockManager,
				mockSpecManager *spec.MockManager,
				_ *fileio.MockReadWriter,
				_ *hook.MockManager,
				_ *client.MockEnrollment,
				mockSystemInfoManager *systeminfo.MockManager,
				mockLifecycleInitializer *lifecycle.MockInitializer,
				mockExecutor *executer.MockExecuter,
				mockIdentityProvider *identity.MockProvider,
				mockManagement *client.MockManagement,
			) {
				gomock.InOrder(
					mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
					mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
					mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
					mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
					mockStatusManager.EXPECT().SetClient(gomock.Any()),
					mockSpecManager.EXPECT().SetClient(gomock.Any()),
					// ensurePostEnrollmentHooks uses waitEnrollmentHooksReadyFn (set in test body)
					mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSystemInfoManager.EXPECT().IsRebooted().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("1"),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil),
				)
			},
		},
		{
			name: "initialization enrolled with OS upgrade",
			setupMocks: func(
				mockStatusManager *status.MockManager,
				mockSpecManager *spec.MockManager,
				_ *fileio.MockReadWriter,
				_ *hook.MockManager,
				_ *client.MockEnrollment,
				mockSystemInfoManager *systeminfo.MockManager,
				mockLifecycleInitializer *lifecycle.MockInitializer,
				mockExecutor *executer.MockExecuter,
				mockIdentityProvider *identity.MockProvider,
				mockManagement *client.MockManagement,
			) {
				bootedOSVersion := "2.0.0"
				gomock.InOrder(
					mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
					mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
					mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
					mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
					mockStatusManager.EXPECT().SetClient(gomock.Any()),
					mockSpecManager.EXPECT().SetClient(gomock.Any()),
					// ensurePostEnrollmentHooks uses waitEnrollmentHooksReadyFn (set in test body)
					mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true),
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOSVersion, true, nil),
					mockSystemInfoManager.EXPECT().IsRebooted().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(true),
					mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("2"),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil),
				)
			},
		},
		{
			name: "initialization not enrolled",
			setupMocks: func(
				mockStatusManager *status.MockManager,
				mockSpecManager *spec.MockManager,
				_ *fileio.MockReadWriter,
				_ *hook.MockManager,
				_ *client.MockEnrollment,
				mockSystemInfoManager *systeminfo.MockManager,
				mockLifecycleInitializer *lifecycle.MockInitializer,
				mockExecutor *executer.MockExecuter,
				mockIdentityProvider *identity.MockProvider,
				mockManagement *client.MockManagement,
			) {
				gomock.InOrder(
					mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
					mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
					mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
					mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
					mockStatusManager.EXPECT().SetClient(gomock.Any()),
					mockSpecManager.EXPECT().SetClient(gomock.Any()),
					// ensurePostEnrollmentHooks uses waitEnrollmentHooksReadyFn (set in test body)
					mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSystemInfoManager.EXPECT().IsRebooted().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("2"),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil),
				)
			},
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockStatusManager := status.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)
			mockReadWriter := fileio.NewMockReadWriter(ctrl)
			mockHookManager := hook.NewMockManager(ctrl)
			mockEnrollmentClient := client.NewMockEnrollment(ctrl)
			mockSystemInfoManager := systeminfo.NewMockManager(ctrl)
			mockLifecycleInitializer := lifecycle.NewMockInitializer(ctrl)
			mockExecutor := executer.NewMockExecuter(ctrl)
			mockIdentityProvider := identity.NewMockProvider(ctrl)
			mockManagement := client.NewMockManagement(ctrl)

			log := log.NewPrefixLogger("test")
			podmanClient := client.NewPodman(log, mockExecutor, mockReadWriter, util.NewPollConfig())
			systemdClient := client.NewSystemd(mockExecutor, v1beta1.RootUsername)

			// Fast backoff for tests so ensurePostEnrollmentHooks doesn't sleep.
			fastBackoff := &wait.Backoff{
				Steps:    3,
				Duration: 1 * time.Millisecond,
				Factor:   1.0,
				Cap:      10 * time.Millisecond,
			}

			b := &Bootstrap{
				statusManager:           mockStatusManager,
				specManager:             mockSpecManager,
				hookManager:             mockHookManager,
				lifecycle:               mockLifecycleInitializer,
				deviceReadWriter:        mockReadWriter,
				managementServiceConfig: &baseclient.Config{},
				systemInfoManager:       mockSystemInfoManager,
				podmanClient:            podmanClient,
				systemdClient:           systemdClient,
				identityProvider:        mockIdentityProvider,
				enrollmentHooksBackoff:  fastBackoff,
				waitEnrollmentHooksReadyFn: func(context.Context) (*enrollmentHooksState, error) {
					return &enrollmentHooksState{conditionAbsent: true, condIdx: -1}, nil
				},
				log: log,
			}

			ctx := context.TODO()

			tt.setupMocks(
				mockStatusManager,
				mockSpecManager,
				mockReadWriter,
				mockHookManager,
				mockEnrollmentClient,
				mockSystemInfoManager,
				mockLifecycleInitializer,
				mockExecutor,
				mockIdentityProvider,
				mockManagement,
			)

			err := b.Initialize(ctx)
			if tt.expectedError != nil {
				require.ErrorIs(err, tt.expectedError)
				return
			}
			require.NoError(err)
		})
	}
}

func TestUpdateStatus(t *testing.T) {
	require := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testCases := []struct {
		name           string
		upgrading      bool
		rollbackInfo   spec.RollbackInfo
		rollbackErr    error
		wantReason     string
		wantMessage    string
		wantMsgContain string
		wantContext    *v1beta1.DeviceUpdateContext
	}{
		{
			name:       "When resuming an upgrade it should report ApplyingUpdate",
			upgrading:  true,
			wantReason: string(v1beta1.UpdateStateApplyingUpdate),
		},
		{
			name:       "When not upgrading and no rollback info it should report Updated",
			wantReason: string(v1beta1.UpdateStateUpdated),
		},
		{
			name: "When rollback error has no terminal outcome it should remain RollingBack",
			rollbackInfo: spec.RollbackInfo{
				Version:      "6",
				SpecHash:     "abc123",
				ErrorMessage: "[2026-04-23 12:00:00] While Preparing: prefetch failed for quay.io/flightctl/images:doesnotexist: required resource not found",
			},
			wantReason:     string(v1beta1.UpdateStateRollingBack),
			wantMsgContain: "prefetch failed for quay.io/flightctl/images:doesnotexist",
		},
		{
			name: "When rollback completed it should report Error and the persisted context",
			rollbackInfo: spec.RollbackInfo{
				ErrorMessage: "Failed to apply requested OS image",
				Outcome:      v1beta1.DeviceUpdateContextRollbackCompleted,
			},
			wantReason:     string(v1beta1.UpdateStateError),
			wantMsgContain: "Failed to apply requested OS image",
			wantContext:    lo.ToPtr(v1beta1.DeviceUpdateContextRollbackCompleted),
		},
		{
			name: "When rollback failed it should retain both causes after reboot",
			rollbackInfo: spec.RollbackInfo{
				ErrorMessage: "Failed to apply requested OS image",
				Cause:        "rollback disk write failed",
				Outcome:      v1beta1.DeviceUpdateContextRollbackFailed,
			},
			wantReason:     string(v1beta1.UpdateStateError),
			wantMsgContain: "rollback disk write failed",
			wantContext:    lo.ToPtr(v1beta1.DeviceUpdateContextRollbackFailed),
		},
		{
			name:         "When rollback info has a version but no error it should report Error for that version",
			rollbackInfo: spec.RollbackInfo{Version: "6", SpecHash: "abc123"},
			wantReason:   string(v1beta1.UpdateStateError),
			wantMessage:  "Failed to update to renderedVersion: 6",
		},
		{
			name:        "When rollback info cannot be read it should not report Updated",
			rollbackErr: errors.New("disk error"),
			wantReason:  string(v1beta1.UpdateStateError),
			wantMessage: "Cannot determine rollback outcome: failed to read rollback record: disk error",
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockStatusManager := status.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)

			mockSpecManager.EXPECT().IsUpgrading().Return(tt.upgrading)
			if !tt.upgrading {
				mockSpecManager.EXPECT().GetRollbackInfo().Return(tt.rollbackInfo, tt.rollbackErr)
			}
			mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("1")

			var gotCondition v1beta1.Condition
			var gotSummary v1beta1.DeviceSummaryStatus
			var gotContext *v1beta1.DeviceUpdateContext
			mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, fns ...status.UpdateStatusFn) (*v1beta1.DeviceStatus, error) {
					ds := &v1beta1.DeviceStatus{Summary: v1beta1.DeviceSummaryStatus{Status: v1beta1.DeviceSummaryStatusRebooting}}
					for _, fn := range fns {
						require.NoError(fn(ds))
					}
					cond := v1beta1.FindStatusCondition(ds.Conditions, v1beta1.ConditionTypeDeviceUpdating)
					require.NotNil(cond)
					gotCondition = *cond
					gotSummary = ds.Summary
					gotContext = ds.UpdateContext
					return ds, nil
				},
			)

			b := &Bootstrap{
				statusManager: mockStatusManager,
				specManager:   mockSpecManager,
				log:           log.NewPrefixLogger("test"),
			}
			require.NoError(b.updateStatus(ctx))

			require.Equal(tt.wantReason, gotCondition.Reason)
			require.Equal(v1beta1.DeviceSummaryStatusOnline, gotSummary.Status)
			require.Equal(tt.wantContext, gotContext)
			if tt.wantMessage != "" {
				require.Equal(tt.wantMessage, gotCondition.Message)
			}
			if tt.wantMsgContain != "" {
				require.Contains(gotCondition.Message, tt.wantMsgContain)
			}
		})
	}
}

func TestBootstrapCheckRollback(t *testing.T) {
	require := require.New(t)
	mockErr := errors.New("mock error")
	bootedOS := "1.0.0"
	desiredOS := "2.0.0"

	testCases := []struct {
		name               string
		setupMocks         func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager)
		expectedError      error
		wantRollbackFailed bool
	}{
		{
			name: "happy path",
			setupMocks: func(_ *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, true, nil)
			},
		},
		{
			name: "successfully handles no rollback",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(false, nil),
				)
			},
		},
		{
			name: "successfully handles rollback",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(true, nil),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil),
					mockSpecManager.EXPECT().Rollback(context.TODO(), gomock.Any()).Return(nil),
					mockSpecManager.EXPECT().RenderedVersion(spec.Desired).Return("2"),
					mockStatusManager.EXPECT().UpdateCondition(gomock.Any(), gomock.Any()).Return(nil),
				)
			},
		},
		{
			name: "When saving the diagnostic fails it should still restore the rollback spec",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(true, nil),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(mockErr),
					mockSpecManager.EXPECT().Rollback(context.TODO(), gomock.Any()).Return(nil),
					mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(mockErr),
					mockSpecManager.EXPECT().RenderedVersion(spec.Desired).Return("2"),
					mockStatusManager.EXPECT().UpdateCondition(gomock.Any(), gomock.Any()).Return(nil),
				)
			},
		},
		{
			name: "error checking rollback status",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(false, mockErr),
				)
			},
			expectedError: mockErr,
		},
		{
			name: "error during rollback",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(true, nil),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil),
					mockSpecManager.EXPECT().Rollback(context.TODO(), gomock.Any()).Return(mockErr),
				)
			},
			expectedError:      mockErr,
			wantRollbackFailed: true,
		},
		{
			name: "error updating status",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				gomock.InOrder(
					mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return(bootedOS, false, nil),
					mockSpecManager.EXPECT().OSVersion(spec.Desired).Return(desiredOS),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, mockErr),
					mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(false, nil),
				)
			},
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockStatusManager := status.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)

			b := &Bootstrap{
				statusManager: mockStatusManager,
				specManager:   mockSpecManager,
				log:           log.NewPrefixLogger("test"),
			}

			ctx := context.TODO()
			tt.setupMocks(mockStatusManager, mockSpecManager)

			err := b.checkRollback(ctx)
			if tt.expectedError != nil {
				require.ErrorIs(err, tt.expectedError)
				if tt.wantRollbackFailed {
					require.ErrorIs(err, errSpecRollbackFailed)
				}
				return
			}
			require.NoError(err)
		})
	}
}

func TestEnsureBootedOS(t *testing.T) {
	require := require.New(t)
	specErr := errors.New("problem with spec")

	testCases := []struct {
		name          string
		setupMocks    func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager)
		expectedError error
	}{
		{
			name: "happy path - no OS update in progress",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
				mockSpecManager.EXPECT().IsUpgrading().Return(false)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil)
			},
			expectedError: nil,
		},
		{
			name: "no OS update - rollback completed marks version as failed",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
				mockSpecManager.EXPECT().IsUpgrading().Return(false)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{Version: "2", SpecHash: "abc123"}, nil)
				mockSpecManager.EXPECT().SetUpgradeFailed("2", "abc123").Return(nil)
			},
			expectedError: nil,
		},
		{
			name: "no OS update - still upgrading does not mark as failed",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
				mockSpecManager.EXPECT().IsUpgrading().Return(true)
			},
			expectedError: nil,
		},
		{
			name: "OS image reconciliation failure",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", false, specErr)
			},
			expectedError: specErr,
		},
		{
			name: "OS image not reconciled triggers rollback",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().OSVersion(gomock.Any()).Return("desired-image")
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("unexpected-booted-image", false, nil)
				mockSpecManager.EXPECT().IsRollingBack(gomock.Any()).Return(true, nil)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil)
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
				mockSpecManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
				mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil)
				mockSpecManager.EXPECT().RenderedVersion(spec.Desired).Return("2")
				mockStatusManager.EXPECT().UpdateCondition(gomock.Any(), gomock.Any()).Return(nil)
			},
			expectedError: nil,
		},
		{
			name: "OS image reconciled",
			setupMocks: func(mockStatusManager *status.MockManager, mockSpecManager *spec.MockManager) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("desired-image", true, nil)
			},
			expectedError: nil,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			log := log.NewPrefixLogger("test")
			mockStatusManager := status.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)

			b := &Bootstrap{
				statusManager: mockStatusManager,
				specManager:   mockSpecManager,
				log:           log,
			}

			tt.setupMocks(mockStatusManager, mockSpecManager)

			err := b.ensureBootedOS(ctx)
			if tt.expectedError != nil {
				require.ErrorIs(err, tt.expectedError)
				return
			}
			require.NoError(err)
		})
	}
}

// patchOpsForCondition builds a gomock.Cond-compatible matcher (func(any) bool)
// that validates the JSON Patch contains test+replace ops for an enrollment
// hooks condition at the given index with the expected status and reason.
func patchOpsForCondition(idx int, expectedStatus v1beta1.ConditionStatus, expectedReason string) func(x any) bool {
	return func(x any) bool {
		patch, ok := x.(v1beta1.PatchRequest)
		if !ok {
			return false
		}
		if len(patch) < 2 {
			return false
		}
		// First op must be a test at the correct index
		testOp := patch[0]
		if testOp.Op != "test" {
			return false
		}
		expectedPath := fmt.Sprintf("/status/conditions/%d/type", idx)
		if testOp.Path != expectedPath {
			return false
		}
		typeVal, ok := testOp.Value.(string)
		if !ok || typeVal != string(v1beta1.ConditionTypeDeviceEnrollmentHooks) {
			return false
		}

		// Remaining ops must be replace ops at the condition index
		for _, op := range patch[1:] {
			if op.Op != "replace" {
				return false
			}
		}

		// Verify reason and status are being set
		foundReason := false
		foundStatus := false
		for _, op := range patch[1:] {
			reasonPath := fmt.Sprintf("/status/conditions/%d/reason", idx)
			statusPath := fmt.Sprintf("/status/conditions/%d/status", idx)
			if op.Path == reasonPath {
				if r, ok := op.Value.(string); ok && r == expectedReason {
					foundReason = true
				}
			}
			if op.Path == statusPath {
				if s, ok := op.Value.(string); ok && s == string(expectedStatus) {
					foundStatus = true
				}
			}
		}
		return foundReason && foundStatus
	}
}

// enrollmentHookOutcomeForStatus builds a gomock.Cond-compatible matcher
// (func(any) bool) that validates a reported enrollment hook outcome.
func enrollmentHookOutcomeForStatus(expectedStatus v1beta1.EnrollmentHookOutcomeStatus, messageContains string) func(x any) bool {
	return func(x any) bool {
		outcome, ok := x.(v1beta1.EnrollmentHookOutcome)
		if !ok || outcome.Status != expectedStatus || outcome.ObservedAt.IsZero() {
			return false
		}
		if messageContains == "" {
			return true
		}
		return outcome.Message != nil && strings.Contains(*outcome.Message, messageContains)
	}
}

func TestEnsureBootedOSDefersCompletedRollbackUntilSpecSync(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockSpecManager := spec.NewMockManager(ctrl)
	mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
	mockSpecManager.EXPECT().IsUpgrading().Return(false)
	mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{
		Version:      "6",
		SpecHash:     "abc123",
		ErrorMessage: "failed to apply requested OS image",
	}, nil)
	mockSpecManager.EXPECT().SetUpgradeFailed("6", "abc123").Return(nil)

	b := &Bootstrap{specManager: mockSpecManager, log: log.NewPrefixLogger("test")}
	require.NoError(t, b.ensureBootedOS(context.Background()))
	require.NotNil(t, b.PendingRollbackResult())
	require.Empty(t, b.PendingRollbackResult().Outcome)
}

func TestEnsureBootedOSDefersConfigOnlyRollbackConfirmation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockSpecManager := spec.NewMockManager(ctrl)
	mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
	mockSpecManager.EXPECT().IsUpgrading().Return(false)
	mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{ErrorMessage: "config update failed"}, nil)

	b := &Bootstrap{specManager: mockSpecManager, log: log.NewPrefixLogger("test")}
	require.NoError(t, b.ensureBootedOS(context.Background()))
	require.NotNil(t, b.PendingRollbackResult())
	require.Empty(t, b.PendingRollbackResult().Outcome)
}

func TestEmptyOSTargetConfirmsRollbackAfterSync(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	specManager := spec.NewMockManager(ctrl)
	desired := &v1beta1.Device{Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{}}}
	specManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
	specManager.EXPECT().IsUpgrading().Return(false)
	specManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{ErrorMessage: "config update failed"}, nil)

	b := &Bootstrap{specManager: specManager, log: log.NewPrefixLogger("test")}
	require.NoError(t, b.ensureBootedOS(context.Background()))
	require.NotNil(t, b.PendingRollbackResult())
	require.Empty(t, b.PendingRollbackResult().Outcome)

	management := client.NewMockManagement(ctrl)
	statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	statusManager.SetClient(management)
	agent := &Agent{statusManager: statusManager, specManager: specManager, pendingRollbackResult: b.PendingRollbackResult(), log: log.NewPrefixLogger("test")}
	specManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackCompleted, "", "config update failed").Return(nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)
	agent.confirmPendingRollback(context.Background(), desired)
	require.Nil(t, agent.pendingRollbackResult)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackCompleted, *statusManager.Get(context.Background()).UpdateContext)
}

func TestEnsurePostEnrollmentHooks(t *testing.T) {
	require := require.New(t)

	testDeviceName := "test-device-fp"
	testLabels := map[string]string{"env": "prod", "role": "edge"}
	testCertPEM := []byte("") // empty cert = nil CertificateMetadata, acceptable for tests
	serverErr := errors.New("server unavailable")
	const condIdx = 1

	stateFor := func(reason string, condStatus v1beta1.ConditionStatus, failurePolicy v1beta1.FailurePolicyType) *enrollmentHooksState {
		return &enrollmentHooksState{
			reason:        reason,
			status:        condStatus,
			condIdx:       condIdx,
			failurePolicy: failurePolicy,
			labels:        testLabels,
		}
	}

	testCases := []struct {
		name       string
		readyState *enrollmentHooksState
		readyErr   error
		waitFn     func(context.Context) (*enrollmentHooksState, error)
		setupMocks func(
			mockManagement *client.MockManagement,
			mockHookManager *hook.MockManager,
			mockStatusManager *status.MockManager,
			mockIdentityProvider *identity.MockProvider,
		)
		expectedError  error
		expectContinue bool
	}{
		{
			name:       "When no enrollment hooks condition exists it should proceed without running hooks",
			readyState: &enrollmentHooksState{conditionAbsent: true, condIdx: -1},
			setupMocks: func(
				_ *client.MockManagement,
				_ *hook.MockManager,
				_ *status.MockManager,
				_ *identity.MockProvider,
			) {
			},
			expectContinue: true,
		},
		{
			name:       "When condition transitions to Pending it should run hooks and report Succeeded through the status write",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks: func(
				mockManagement *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, enrollCtx *hook.EnrollmentContext) error {
						require.Equal(testDeviceName, enrollCtx.DeviceName)
						require.NotNil(enrollCtx.Labels)
						require.Equal("prod", enrollCtx.Labels["env"])
						require.NotNil(enrollCtx.SystemInfo)
						return nil
					})
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(
					gomock.Cond(enrollmentHookOutcomeForStatus(v1beta1.EnrollmentHookOutcomeStatusSucceeded, "hooks completed successfully")),
				).Return(nil)
			},
			expectContinue: true,
		},
		{
			name:          "When condition transitions to Failed it should skip hooks and halt",
			readyState:    stateFor(v1beta1.EnrollmentHooksReasonFailed, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks:    func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectedError: errEnrollmentHooksFailed,
		},
		{
			name:          "When watch times out it should error and halt",
			readyErr:      errEnrollmentHooksTimeout,
			setupMocks:    func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectedError: errEnrollmentHooksTimeout,
		},
		{
			name:       "When condition is Pending it should run hooks and report Succeeded on success",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks: func(
				mockManagement *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, enrollCtx *hook.EnrollmentContext) error {
						require.Equal(testDeviceName, enrollCtx.DeviceName)
						require.NotNil(enrollCtx.Labels)
						require.Equal("prod", enrollCtx.Labels["env"])
						require.NotNil(enrollCtx.SystemInfo)
						return nil
					})
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(
					gomock.Cond(enrollmentHookOutcomeForStatus(v1beta1.EnrollmentHookOutcomeStatusSucceeded, "hooks completed successfully")),
				).Return(nil)
			},
			expectContinue: true,
		},
		{
			name:       "When recording the outcome fails it should halt",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks: func(
				_ *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).Return(nil)
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(gomock.Any()).Return(serverErr)
			},
			expectedError: serverErr,
		},
		{
			name:       "When condition is Pending and hook fails with Block policy it should report Failed and halt",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks: func(
				mockManagement *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).
					Return(errors.New("hook script exited with code 1"))
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(
					gomock.Cond(enrollmentHookOutcomeForStatus(v1beta1.EnrollmentHookOutcomeStatusFailed, "hooks failed")),
				).Return(nil)
				mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, nil)
			},
			expectedError: errEnrollmentHooksFailed,
		},
		{
			name:       "When condition is Pending and hook fails with Continue policy it should report Continued and proceed",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyContinue),
			setupMocks: func(
				mockManagement *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).
					Return(errors.New("hook script exited with code 1"))
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(
					gomock.Cond(enrollmentHookOutcomeForStatus(v1beta1.EnrollmentHookOutcomeStatusContinued, "hooks failed but policy is Continue")),
				).Return(nil)
			},
			expectContinue: true,
		},
		{
			name:       "When hooks succeed it should record the outcome without writing status",
			readyState: stateFor(v1beta1.EnrollmentHooksReasonPending, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks: func(
				_ *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockStatusManager *status.MockManager,
				mockIdentityProvider *identity.MockProvider,
			) {
				mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{
					SystemInfo: v1beta1.DeviceSystemInfo{Architecture: "x86_64"},
				})
				mockIdentityProvider.EXPECT().GetCertificate().Return(testCertPEM, nil)
				mockHookManager.EXPECT().OnAfterEnrolling(gomock.Any(), gomock.Any()).Return(nil)
				mockStatusManager.EXPECT().RecordEnrollmentHookOutcome(
					gomock.Cond(enrollmentHookOutcomeForStatus(v1beta1.EnrollmentHookOutcomeStatusSucceeded, "")),
				).Return(nil)
			},
			expectContinue: true,
		},
		{
			name:          "When condition is already Failed it should skip hooks and halt",
			readyState:    stateFor(v1beta1.EnrollmentHooksReasonFailed, v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks:    func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectedError: errEnrollmentHooksFailed,
		},
		{
			name:           "When condition is already Succeeded it should proceed without running hooks",
			readyState:     stateFor(v1beta1.EnrollmentHooksReasonSucceeded, v1beta1.ConditionStatusTrue, v1beta1.FailurePolicyBlock),
			setupMocks:     func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectContinue: true,
		},
		{
			name:           "When condition is already Continued it should proceed without running hooks",
			readyState:     stateFor(v1beta1.EnrollmentHooksReasonContinued, v1beta1.ConditionStatusTrue, v1beta1.FailurePolicyContinue),
			setupMocks:     func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectContinue: true,
		},
		{
			name:           "When condition is ManualOverride it should proceed without running hooks",
			readyState:     stateFor(v1beta1.EnrollmentHooksReasonManualOverride, v1beta1.ConditionStatusTrue, v1beta1.FailurePolicyBlock),
			setupMocks:     func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectContinue: true,
		},
		{
			name:          "When condition has unknown reason with status False it should halt",
			readyState:    stateFor("SomeFutureReason", v1beta1.ConditionStatusFalse, v1beta1.FailurePolicyBlock),
			setupMocks:    func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectedError: errEnrollmentHooksFailed,
		},
		{
			name:           "When condition has unknown reason with status True it should proceed without running hooks",
			readyState:     stateFor("SomeFutureReason", v1beta1.ConditionStatusTrue, v1beta1.FailurePolicyBlock),
			setupMocks:     func(*client.MockManagement, *hook.MockManager, *status.MockManager, *identity.MockProvider) {},
			expectContinue: true,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockManagement := client.NewMockManagement(ctrl)
			mockHookManager := hook.NewMockManager(ctrl)
			mockStatusManager := status.NewMockManager(ctrl)
			mockIdentityProvider := identity.NewMockProvider(ctrl)

			fastBackoff := &wait.Backoff{
				Steps:    3,
				Duration: 1 * time.Millisecond,
				Factor:   1.0,
				Cap:      10 * time.Millisecond,
			}

			b := &Bootstrap{
				deviceName:             testDeviceName,
				managementClient:       mockManagement,
				hookManager:            mockHookManager,
				statusManager:          mockStatusManager,
				identityProvider:       mockIdentityProvider,
				enrollmentHooksBackoff: fastBackoff,
				waitEnrollmentHooksReadyFn: func(ctx context.Context) (*enrollmentHooksState, error) {
					if tt.waitFn != nil {
						return tt.waitFn(ctx)
					}
					if tt.readyErr != nil {
						return nil, tt.readyErr
					}
					return tt.readyState, nil
				},
				log: log.NewPrefixLogger("test"),
			}

			tt.setupMocks(
				mockManagement,
				mockHookManager,
				mockStatusManager,
				mockIdentityProvider,
			)

			err := b.ensurePostEnrollmentHooks(context.TODO())
			if tt.expectedError != nil {
				require.ErrorIs(err, tt.expectedError)
				return
			}
			require.NoError(err)
		})
	}
}

func TestFlushEnrollmentHookOutcome(t *testing.T) {
	outcome := v1beta1.EnrollmentHookOutcome{
		Status:     v1beta1.EnrollmentHookOutcomeStatusSucceeded,
		Message:    lo.ToPtr("hooks completed successfully"),
		ObservedAt: time.Now().UTC(),
	}

	newBootstrap := func(ctrl *gomock.Controller) (*Bootstrap, *status.MockManager, *client.MockManagement) {
		mockStatusManager := status.NewMockManager(ctrl)
		mockManagement := client.NewMockManagement(ctrl)
		b := &Bootstrap{
			deviceName:             "test-device",
			managementClient:       mockManagement,
			statusManager:          mockStatusManager,
			enrollmentHookOutcome:  &outcome,
			enrollmentHookCondIdx:  1,
			enrollmentHooksBackoff: &wait.Backoff{Steps: 3, Duration: time.Millisecond, Factor: 1.0, Cap: 5 * time.Millisecond},
			log:                    log.NewPrefixLogger("test"),
		}
		return b, mockStatusManager, mockManagement
	}

	deviceWithCondition := func(condStatus v1beta1.ConditionStatus, reason string) *v1beta1.Device {
		return &v1beta1.Device{Status: &v1beta1.DeviceStatus{Conditions: []v1beta1.Condition{{
			Type:   v1beta1.ConditionTypeDeviceEnrollmentHooks,
			Status: condStatus,
			Reason: reason,
		}}}}
	}

	t.Run("When the regular status update accepts the outcome it should clear it", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, _ := newBootstrap(ctrl)

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, nil)
		require.NoError(t, b.flushEnrollmentHookOutcome(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the regular status update fails transiently it should retry", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, _ := newBootstrap(ctrl)

		gomock.InOrder(
			mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, errors.New("temporary failure")),
			mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, nil),
		)
		require.NoError(t, b.flushEnrollmentHookOutcome(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the server already accepted the outcome it should clear the local copy", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict)
		mockStatusManager.EXPECT().ClearEnrollmentHookOutcome()
		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").
			Return(deviceWithCondition(v1beta1.ConditionStatusTrue, v1beta1.EnrollmentHooksReasonSucceeded), 200, nil)

		require.NoError(t, b.flushEnrollmentHookOutcome(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the conflict is NotifyPending it should retry with the outer backoff", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)
		b.waitEnrollmentHooksReadyFn = func(context.Context) (*enrollmentHooksState, error) {
			t.Fatal("conflict retry must not start a nested enrollment watch")
			return nil, nil
		}

		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").
			Return(deviceWithCondition(v1beta1.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonNotifyPending), 200, nil)
		gomock.InOrder(
			mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict),
			mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, nil),
		)

		require.NoError(t, b.flushEnrollmentHookOutcome(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the server has no status contract it should patch the condition", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrStatusContractUnsupported)
		mockStatusManager.EXPECT().ClearEnrollmentHookOutcome()
		mockManagement.EXPECT().PatchDeviceStatus(gomock.Any(), "test-device",
			gomock.Cond(patchOpsForCondition(1, v1beta1.ConditionStatusTrue, v1beta1.EnrollmentHooksReasonSucceeded)),
		).Return(nil)

		require.NoError(t, b.flushEnrollmentHookOutcome(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the status update keeps failing it should return the error and keep the outcome", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, _ := newBootstrap(ctrl)

		serverErr := errors.New("server unavailable")
		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, serverErr).Times(3)

		err := b.flushEnrollmentHookOutcome(context.Background())
		require.ErrorIs(t, err, serverErr)
		require.NotNil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the conflict read fails it should return the error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)

		serverErr := errors.New("server unavailable")
		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict).Times(3)
		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").Return(nil, 500, serverErr).Times(3)

		err := b.flushEnrollmentHookOutcome(context.Background())
		require.ErrorIs(t, err, serverErr)
		require.NotNil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the conflict remains NotifyPending it should keep the outcome", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)
		b.waitEnrollmentHooksReadyFn = func(context.Context) (*enrollmentHooksState, error) {
			t.Fatal("conflict retry must not start a nested enrollment watch")
			return nil, nil
		}

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict).Times(3)
		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").
			Return(deviceWithCondition(v1beta1.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonNotifyPending), 200, nil).Times(3)

		err := b.flushEnrollmentHookOutcome(context.Background())
		require.Error(t, err)
		require.NotNil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the conflict state has no enrollment condition it should keep the outcome", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict)
		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").
			Return(&v1beta1.Device{Status: &v1beta1.DeviceStatus{}}, 200, nil)

		err := b.flushEnrollmentHookOutcome(context.Background())
		require.ErrorContains(t, err, "condition is absent")
		require.NotNil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the conflict state is unrecognized it should keep the outcome", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockManagement := newBootstrap(ctrl)

		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, client.ErrEnrollmentHookTransitionConflict)
		mockManagement.EXPECT().GetDeviceStatus(gomock.Any(), "test-device").
			Return(deviceWithCondition(v1beta1.ConditionStatusTrue, "FutureState"), 200, nil)

		err := b.flushEnrollmentHookOutcome(context.Background())
		require.ErrorContains(t, err, "after a transition conflict")
		require.NotNil(t, b.enrollmentHookOutcome)
	})

	t.Run("When no outcome is pending it should use the regular status update", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, _ := newBootstrap(ctrl)
		b.enrollmentHookOutcome = nil

		serverErr := errors.New("server unavailable")
		mockStatusManager.EXPECT().Update(gomock.Any()).Return(nil, serverErr)

		require.ErrorIs(t, b.flushEnrollmentHookOutcome(context.Background()), serverErr)
	})
}

func TestUpdateStatusDeliversRecordedOutcome(t *testing.T) {
	newBootstrap := func(ctrl *gomock.Controller) (*Bootstrap, *status.MockManager, *spec.MockManager) {
		mockStatusManager := status.NewMockManager(ctrl)
		mockSpecManager := spec.NewMockManager(ctrl)
		return &Bootstrap{
			statusManager:         mockStatusManager,
			specManager:           mockSpecManager,
			enrollmentHookOutcome: &v1beta1.EnrollmentHookOutcome{Status: v1beta1.EnrollmentHookOutcomeStatusSucceeded},
			enrollmentHooksBackoff: &wait.Backoff{
				Steps:    3,
				Duration: 1 * time.Millisecond,
				Factor:   1.0,
				Cap:      10 * time.Millisecond,
			},
			log: log.NewPrefixLogger("test"),
		}, mockStatusManager, mockSpecManager
	}

	expectStatusInputs := func(mockSpecManager *spec.MockManager) {
		mockSpecManager.EXPECT().IsUpgrading().Return(false)
		mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil)
		mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("1")
	}

	t.Run("When the outcome is accepted it should return nil", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockSpecManager := newBootstrap(ctrl)
		expectStatusInputs(mockSpecManager)
		mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)

		require.NoError(t, b.updateStatus(context.Background()))
		require.Nil(t, b.enrollmentHookOutcome)
	})

	t.Run("When the outcome cannot be delivered it should return the error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		b, mockStatusManager, mockSpecManager := newBootstrap(ctrl)
		expectStatusInputs(mockSpecManager)
		serverErr := errors.New("server unavailable")
		mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, serverErr).Times(3)

		require.ErrorIs(t, b.updateStatus(context.Background()), serverErr)
		require.NotNil(t, b.enrollmentHookOutcome)
	})
}

func TestEnsurePostEnrollmentHooks_ContextCanceled(t *testing.T) {
	require := require.New(t)

	b := &Bootstrap{
		deviceName: "test-device",
		enrollmentHooksBackoff: &wait.Backoff{
			Steps:    10,
			Duration: 50 * time.Millisecond,
			Factor:   1.0,
			Cap:      50 * time.Millisecond,
		},
		waitEnrollmentHooksReadyFn: func(ctx context.Context) (*enrollmentHooksState, error) {
			return nil, fmt.Errorf("waiting for enrollment hooks readiness: %w", ctx.Err())
		},
		log: log.NewPrefixLogger("test"),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := b.ensurePostEnrollmentHooks(ctx)
	require.ErrorIs(err, context.Canceled)
	require.NotErrorIs(err, errEnrollmentHooksTimeout)
}

func TestBootstrapInitializePostEnrollmentOrdering(t *testing.T) {
	require := require.New(t)
	testDeviceName := "test-device"

	testCases := []struct {
		name       string
		setupMocks func(
			mockStatusManager *status.MockManager,
			mockSpecManager *spec.MockManager,
			mockHookManager *hook.MockManager,
			mockSystemInfoManager *systeminfo.MockManager,
			mockLifecycleInitializer *lifecycle.MockInitializer,
			mockExecutor *executer.MockExecuter,
			mockIdentityProvider *identity.MockProvider,
			mockManagement *client.MockManagement,
			mockReadWriter *fileio.MockReadWriter,
		)
		expectedError error
	}{
		{
			name: "When post-enrollment hooks succeed it should proceed through ensureBootstrap in order",
			setupMocks: func(
				mockStatusManager *status.MockManager,
				mockSpecManager *spec.MockManager,
				_ *hook.MockManager,
				mockSystemInfoManager *systeminfo.MockManager,
				mockLifecycleInitializer *lifecycle.MockInitializer,
				mockExecutor *executer.MockExecuter,
				mockIdentityProvider *identity.MockProvider,
				mockManagement *client.MockManagement,
				_ *fileio.MockReadWriter,
			) {
				// Verify the ordering: SetClient → waitEnrollmentHooks → ShouldApplyOSImageUpdate (ensureBootstrap)
				gomock.InOrder(
					mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
					mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
					mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
					mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
					// setManagementClient
					mockStatusManager.EXPECT().SetClient(gomock.Any()),
					mockSpecManager.EXPECT().SetClient(gomock.Any()),
					// ensurePostEnrollmentHooks uses waitEnrollmentHooksReadyFn (set in test body)
					// ensureBootstrap: ensureBootedOS is reached
					mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false),
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSystemInfoManager.EXPECT().IsRebooted().Return(false),
					// updateStatus
					mockSpecManager.EXPECT().IsUpgrading().Return(false),
					mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil),
					mockSpecManager.EXPECT().RenderedVersion(spec.Current).Return("1"),
					mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil),
				)
			},
		},
		{
			name:          "When a saved rollback failure survives restart it should be reported despite an OS status read error",
			setupMocks:    setupSavedRollbackFailure,
			expectedError: errTestOSStatusRead,
		},
		{
			name: "When post-enrollment hooks condition is Failed with Block policy it should prevent ensureBootstrap from running",
			setupMocks: func(
				mockStatusManager *status.MockManager,
				mockSpecManager *spec.MockManager,
				_ *hook.MockManager,
				_ *systeminfo.MockManager,
				mockLifecycleInitializer *lifecycle.MockInitializer,
				mockExecutor *executer.MockExecuter,
				mockIdentityProvider *identity.MockProvider,
				mockManagement *client.MockManagement,
				_ *fileio.MockReadWriter,
			) {
				gomock.InOrder(
					mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
					mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
					mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
					mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
					mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
					// setManagementClient
					mockStatusManager.EXPECT().SetClient(gomock.Any()),
					mockSpecManager.EXPECT().SetClient(gomock.Any()),
				)
				// ShouldApplyOSImageUpdate is NOT expected — ensureBootstrap must not be reached
			},
			expectedError: errEnrollmentHooksFailed,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockStatusManager := status.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)
			mockReadWriter := fileio.NewMockReadWriter(ctrl)
			mockHookManager := hook.NewMockManager(ctrl)
			mockSystemInfoManager := systeminfo.NewMockManager(ctrl)
			mockLifecycleInitializer := lifecycle.NewMockInitializer(ctrl)
			mockExecutor := executer.NewMockExecuter(ctrl)
			mockIdentityProvider := identity.NewMockProvider(ctrl)
			mockManagement := client.NewMockManagement(ctrl)

			log := log.NewPrefixLogger("test")
			podmanClient := client.NewPodman(log, mockExecutor, mockReadWriter, util.NewPollConfig())
			systemdClient := client.NewSystemd(mockExecutor, v1beta1.RootUsername)

			fastBackoff := &wait.Backoff{
				Steps:    3,
				Duration: 1 * time.Millisecond,
				Factor:   1.0,
				Cap:      10 * time.Millisecond,
			}

			waitFn := func(context.Context) (*enrollmentHooksState, error) {
				return &enrollmentHooksState{conditionAbsent: true, condIdx: -1}, nil
			}
			if errors.Is(tt.expectedError, errEnrollmentHooksFailed) {
				waitFn = func(context.Context) (*enrollmentHooksState, error) {
					return &enrollmentHooksState{
						reason:        v1beta1.EnrollmentHooksReasonFailed,
						status:        v1beta1.ConditionStatusFalse,
						condIdx:       0,
						failurePolicy: v1beta1.FailurePolicyBlock,
					}, nil
				}
			}

			b := &Bootstrap{
				deviceName:                 testDeviceName,
				statusManager:              mockStatusManager,
				specManager:                mockSpecManager,
				hookManager:                mockHookManager,
				lifecycle:                  mockLifecycleInitializer,
				deviceReadWriter:           mockReadWriter,
				managementServiceConfig:    &baseclient.Config{},
				systemInfoManager:          mockSystemInfoManager,
				podmanClient:               podmanClient,
				systemdClient:              systemdClient,
				identityProvider:           mockIdentityProvider,
				enrollmentHooksBackoff:     fastBackoff,
				waitEnrollmentHooksReadyFn: waitFn,
				log:                        log,
			}

			ctx := context.TODO()

			tt.setupMocks(
				mockStatusManager,
				mockSpecManager,
				mockHookManager,
				mockSystemInfoManager,
				mockLifecycleInitializer,
				mockExecutor,
				mockIdentityProvider,
				mockManagement,
				mockReadWriter,
			)

			err := b.Initialize(ctx)
			if tt.expectedError != nil {
				require.ErrorIs(err, tt.expectedError)
				return
			}
			require.NoError(err)
		})
	}
}

func setupSavedRollbackFailure(
	mockStatusManager *status.MockManager,
	mockSpecManager *spec.MockManager,
	_ *hook.MockManager,
	_ *systeminfo.MockManager,
	mockLifecycleInitializer *lifecycle.MockInitializer,
	mockExecutor *executer.MockExecuter,
	mockIdentityProvider *identity.MockProvider,
	mockManagement *client.MockManagement,
	_ *fileio.MockReadWriter,
) {
	gomock.InOrder(
		mockExecutor.EXPECT().ExecuteWithContext(gomock.Any(), "podman", "--version").Return("podman version 5.4.2", "", 0),
		mockSpecManager.EXPECT().Ensure(gomock.Any()).Return(nil),
		mockStatusManager.EXPECT().Collect(gomock.Any()).Return(nil),
		mockStatusManager.EXPECT().Get(gomock.Any()).Return(&v1beta1.DeviceStatus{}),
		mockLifecycleInitializer.EXPECT().Initialize(gomock.Any(), gomock.Any()).Return(nil),
		mockIdentityProvider.EXPECT().CreateManagementClient(gomock.Any(), gomock.Any()).Return(mockManagement, nil),
		mockStatusManager.EXPECT().SetClient(gomock.Any()),
		mockSpecManager.EXPECT().SetClient(gomock.Any()),
		mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true),
		mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", false, errTestOSStatusRead),
		mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil, nil),
		mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{
			ErrorMessage: "OS update failed",
			Cause:        "rollback sync failed",
			Outcome:      v1beta1.DeviceUpdateContextRollbackFailed,
		}, nil),
		mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil),
	)
}

func TestNewEnrollmentHookOutcomeTruncatesMessage(t *testing.T) {
	long := strings.Repeat("a", v1beta1.MaxEnrollmentHookOutcomeMessageLength+50)
	outcome := newEnrollmentHookOutcome(v1beta1.EnrollmentHookOutcomeStatusFailed, long)
	require.NotNil(t, outcome.Message)
	require.LessOrEqual(t, len(*outcome.Message), v1beta1.MaxEnrollmentHookOutcomeMessageLength)
	require.True(t, strings.HasSuffix(*outcome.Message, "..."))

	multibyte := strings.Repeat("é", v1beta1.MaxEnrollmentHookOutcomeMessageLength+50)
	outcome = newEnrollmentHookOutcome(v1beta1.EnrollmentHookOutcomeStatusFailed, multibyte)
	require.NotNil(t, outcome.Message)
	require.True(t, utf8.ValidString(*outcome.Message))
	require.LessOrEqual(t, utf8.RuneCountInString(*outcome.Message), v1beta1.MaxEnrollmentHookOutcomeMessageLength)
	require.Equal(t, strings.Repeat("é", v1beta1.MaxEnrollmentHookOutcomeMessageLength-len("..."))+"...", *outcome.Message)

	short := "hooks completed successfully"
	outcome = newEnrollmentHookOutcome(v1beta1.EnrollmentHookOutcomeStatusSucceeded, short)
	require.Equal(t, short, *outcome.Message)
}
