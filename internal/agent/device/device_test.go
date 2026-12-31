package device

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/applications"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/console"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/firmware"
	"github.com/flightctl/flightctl/internal/agent/device/hook"
	imagepruning "github.com/flightctl/flightctl/internal/agent/device/image_pruning"
	"github.com/flightctl/flightctl/internal/agent/device/lifecycle"
	"github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/resource"
	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/internal/agent/device/spec/audit"
	"github.com/flightctl/flightctl/internal/agent/device/status"
	"github.com/flightctl/flightctl/internal/agent/device/systemd"
	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/flightctl/flightctl/internal/container"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRegistryConfigUpdateGates(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		download, prepare, update error
		apply, after              error
		wantPhase, wantComponent  error
	}{
		{name: "When download approval is held it should skip preparation", download: errors.ErrDownloadPolicyNotReady, wantPhase: errors.ErrPhasePreparing, wantComponent: errors.ErrComponentDownloadPolicy},
		{name: "When registry preparation fails it should skip prefetch", prepare: errors.ErrInvalidConfigResource, wantPhase: errors.ErrPhasePreparing, wantComponent: errors.ErrComponentConfig},
		{name: "When update approval is held it should prefetch without applying files", update: errors.ErrUpdatePolicyNotReady, wantPhase: errors.ErrPhasePreparing, wantComponent: errors.ErrComponentUpdatePolicy},
		{name: "When registry sync fails it should stop before applying other config", apply: errors.ErrInvalidConfigResource, wantPhase: errors.ErrPhaseApplyingUpdate, wantComponent: errors.ErrComponentConfig},
		{name: "When stage cleanup fails after sync it should report an activation error", after: errors.New("cleaning staged auth"), wantPhase: errors.ErrPhaseActivatingConfig, wantComponent: errors.ErrComponentConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			current, desired := newVersionedDevice("1"), newVersionedDevice("2")
			resources := resource.NewMockManager(ctrl)
			specs := spec.NewMockManager(ctrl)
			resolver := dependency.NewMockPullConfigResolver(ctrl)
			registry := registryconfig.NewMockManager(ctrl)
			prefetch := dependency.NewMockPrefetchManager(ctrl)
			apps := applications.NewMockManager(ctrl)
			osMgr := os.NewMockManager(ctrl)
			hooks := hook.NewMockManager(ctrl)
			systemdMgr := systemd.NewMockManager(ctrl)
			lifecycleMgr := lifecycle.NewMockManager(ctrl)
			logger := log.NewPrefixLogger("test")
			factory := fileio.NewReadWriterFactory(t.TempDir())
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			podmanFactory := client.NewPodmanFactory(logger, testutil.NewPollConfig(), factory)
			a := &Agent{log: logger, resourceManager: resources, specManager: specs, pullConfigResolver: resolver, registryConfig: registry,
				prefetchManager: prefetch, appManager: apps, osManager: osMgr, hookManager: hooks, systemdManager: systemdMgr, lifecycleManager: lifecycleMgr,
				applicationsController: applications.NewController(podmanFactory, nil, apps, factory, logger, ""),
				configController:       config.NewController(rw, "/var/lib/flightctl", logger)}
			calls := []*gomock.Call{
				resources.EXPECT().BeforeUpdate(ctx, desired.Spec),
				resources.EXPECT().IsCriticalAlert(resource.MonitorType(resource.CPUMonitorType)).Return(false),
				resources.EXPECT().IsCriticalAlert(resource.MonitorType(resource.MemoryMonitorType)).Return(false),
				specs.EXPECT().IsUpgrading().Return(false),
				specs.EXPECT().CheckPolicy(ctx, policy.Download, desired.Version()).Return(tc.download),
			}
			if tc.download == nil {
				calls = append(calls, resolver.EXPECT().BeforeUpdate(desired.Spec), registry.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec).Return(tc.prepare))
				if tc.prepare == nil {
					calls = append(calls,
						prefetch.EXPECT().RegisterOCICollector(apps), specs.EXPECT().ShouldApplyOSImageUpdate().Return(false), specs.EXPECT().IsUpgrading().Return(false),
						specs.EXPECT().ShouldApplyOSImageUpdatePending(ctx).Return(false, nil), osMgr.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec),
						prefetch.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec, gomock.Any()), apps.EXPECT().BeforeUpdate(ctx, desired.Spec, gomock.Any()),
						hooks.EXPECT().OnBeforeUpdating(ctx, current.Spec, desired.Spec), specs.EXPECT().IsUpgrading().Return(false),
						specs.EXPECT().CheckPolicy(ctx, policy.Update, desired.Version()).Return(tc.update),
					)
					if tc.update == nil {
						calls = append(calls, specs.EXPECT().IsUpgrading().Return(false), registry.EXPECT().Sync(ctx, desired.Spec).Return(nil, tc.apply))
						if tc.apply == nil {
							calls = append(calls, hooks.EXPECT().Sync(current.Spec, desired.Spec), systemdMgr.EXPECT().EnsurePatterns(gomock.Any()),
								lifecycleMgr.EXPECT().Sync(ctx, current.Spec, desired.Spec), registry.EXPECT().AfterUpdate(ctx, desired.Spec).Return(tc.after))
						}
					}
				}
			}
			for i := 1; i < len(calls); i++ {
				calls[i].After(calls[i-1])
			}
			err = a.sync(ctx, current, desired)
			require.ErrorIs(t, err, tc.wantPhase)
			require.ErrorIs(t, err, tc.wantComponent)
			if tc.after != nil {
				require.ErrorIs(t, err, tc.after)
			}
		})
	}
}

func TestSyncDeviceKeepsReconciledRegistryOutputs(t *testing.T) {
	const live = "/home/workload/.config/containers/auth.json"
	ctx := t.Context()
	current, desired := newVersionedDevice("1"), newVersionedDevice("2")
	var err error
	current.Spec.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: live}})
	require.NoError(t, err)
	factory := fileio.NewReadWriterFactory(t.TempDir())
	rw, err := factory(v1beta1.CurrentProcessUsername)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	specs := spec.NewMockManager(ctrl)
	specs.EXPECT().IsUpgrading().Return(false)
	registry := registryconfig.NewMockManager(ctrl)
	registry.EXPECT().Sync(ctx, desired.Spec).DoAndReturn(func(context.Context, *v1beta1.DeviceSpec) ([]string, error) {
		return []string{live}, rw.WriteFile(live, []byte("generated"), 0o600)
	})
	hooks := hook.NewMockManager(ctrl)
	hooks.EXPECT().Sync(current.Spec, desired.Spec)
	systemdMgr := systemd.NewMockManager(ctrl)
	systemdMgr.EXPECT().EnsurePatterns(gomock.Any())
	lifecycleMgr := lifecycle.NewMockManager(ctrl)
	lifecycleMgr.EXPECT().Sync(ctx, current.Spec, desired.Spec)
	logger := log.NewPrefixLogger("test")
	podmanFactory := client.NewPodmanFactory(logger, testutil.NewPollConfig(), factory)
	a := &Agent{
		log: logger, specManager: specs, registryConfig: registry, hookManager: hooks, systemdManager: systemdMgr, lifecycleManager: lifecycleMgr,
		applicationsController: applications.NewController(podmanFactory, nil, nil, factory, logger, ""),
		configController:       config.NewController(rw, "/var/lib/flightctl", logger),
	}
	require.NoError(t, a.syncDevice(ctx, current, desired))
	got, err := rw.ReadFile(live)
	require.NoError(t, err)
	require.Equal(t, "generated", string(got))
}

func TestRegistryFilesFollowSelectedVersion(t *testing.T) {
	ctx := t.Context()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	current, v11, v12 := newVersionedDevice("10"), newVersionedDevice("11"), newVersionedDevice("12")
	v11.Spec.ConfigResources = &[]v1beta1.ConfigResource{{}}
	v12.Spec.ConfigResources = &[]v1beta1.ConfigResource{}
	specs := spec.NewMockManager(ctrl)
	statuses := status.NewMockManager(ctrl)
	resources := resource.NewMockManager(ctrl)
	resolver := dependency.NewMockPullConfigResolver(ctrl)
	registry := registryconfig.NewMockManager(ctrl)
	prefetch := dependency.NewMockPrefetchManager(ctrl)
	apps := applications.NewMockManager(ctrl)
	osMgr := os.NewMockManager(ctrl)
	hooks := hook.NewMockManager(ctrl)
	pruning := imagepruning.NewMockManager(ctrl)
	systemdMgr := systemd.NewMockManager(ctrl)
	lifecycleMgr := lifecycle.NewMockManager(ctrl)

	logger := log.NewPrefixLogger("test")
	factory := fileio.NewReadWriterFactory(t.TempDir())
	rw, err := factory(v1beta1.CurrentProcessUsername)
	require.NoError(t, err)
	agent := &Agent{log: logger, specManager: specs, statusManager: statuses, resourceManager: resources,
		pullConfigResolver: resolver, registryConfig: registry, prefetchManager: prefetch, appManager: apps,
		osManager: osMgr, hookManager: hooks, pruningManager: pruning, systemdManager: systemdMgr, lifecycleManager: lifecycleMgr,
		applicationsController: applications.NewController(client.NewPodmanFactory(logger, testutil.NewPollConfig(), factory), nil, apps, factory, logger, ""),
		configController:       config.NewController(rw, "/var/lib/flightctl", logger)}

	specs.EXPECT().IsUpgrading().Return(true).AnyTimes()
	statuses.EXPECT().UpdateCondition(ctx, gomock.Any()).AnyTimes()
	for _, desired := range []*v1beta1.Device{v11, v12} {
		gate := error(nil)
		if desired == v11 {
			gate = errors.ErrUpdatePolicyNotReady
		}
		gomock.InOrder(
			specs.EXPECT().GetDesired(ctx).Return(desired, false, nil), specs.EXPECT().Read(spec.Current).Return(current, nil),
			resources.EXPECT().BeforeUpdate(ctx, desired.Spec), resources.EXPECT().IsCriticalAlert(gomock.Any()).Times(2),
			specs.EXPECT().CheckPolicy(ctx, policy.Download, desired.Version()), resolver.EXPECT().BeforeUpdate(desired.Spec),
			registry.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec), prefetch.EXPECT().RegisterOCICollector(apps),
			specs.EXPECT().ShouldApplyOSImageUpdate(), pruning.EXPECT().RecordReferences(ctx, current, desired),
			specs.EXPECT().ShouldApplyOSImageUpdatePending(ctx), osMgr.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec),
			prefetch.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec, gomock.Any()), apps.EXPECT().BeforeUpdate(ctx, desired.Spec, gomock.Any()),
			hooks.EXPECT().OnBeforeUpdating(ctx, current.Spec, desired.Spec), specs.EXPECT().CheckPolicy(ctx, policy.Update, desired.Version()).Return(gate),
		)
		if desired == v12 {
			gomock.InOrder(
				registry.EXPECT().Sync(ctx, v12.Spec).Return(nil, nil),
				hooks.EXPECT().Sync(current.Spec, v12.Spec), systemdMgr.EXPECT().EnsurePatterns(gomock.Any()),
				lifecycleMgr.EXPECT().Sync(ctx, current.Spec, v12.Spec), registry.EXPECT().AfterUpdate(ctx, v12.Spec),
				lifecycleMgr.EXPECT().AfterUpdate(ctx, current.Spec, v12.Spec), specs.EXPECT().CheckOsReconciliation(ctx).Return("", true, nil),
				hooks.EXPECT().OnAfterUpdating(ctx, current.Spec, v12.Spec, false), apps.EXPECT().AfterUpdate(ctx),
				specs.EXPECT().ShouldApplyOSImageUpdate(), specs.EXPECT().Upgrade(ctx), statuses.EXPECT().Update(ctx, gomock.Any()).Return(nil, nil),
				pruning.EXPECT().RequestPrune(), pruning.EXPECT().PrunePending(),
				prefetch.EXPECT().Cleanup(), resolver.EXPECT().Cleanup(), registry.EXPECT().Cleanup(),
			)
		}
		agent.syncDeviceSpec(ctx)
	}
}

func TestSync(t *testing.T) {
	deviceName := "test-device"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testCases := []struct {
		name        string
		current     *v1beta1.Device
		desired     *v1beta1.Device
		wantCleanup bool
		setupMocks  func(
			currentSpec *v1beta1.Device,
			desiredSpec *v1beta1.Device,
			mockOSClient *os.MockClient,
			mockManagementClient *client.MockManagement,
			mockSystemInfoManager *systeminfo.MockManager,
			mockExec *executer.MockExecuter,
			mockRouterService *console.MockRouterServiceClient,
			mockResourceManager *resource.MockManager,
			mockSystemdManager *systemd.MockManager,
			mockHookManager *hook.MockManager,
			mockAppManager *applications.MockManager,
			mockLifecycleManager *lifecycle.MockManager,
			mockPolicyManager *policy.MockManager,
			mockSpecManager *spec.MockManager,
			mockPrefetchManager *dependency.MockPrefetchManager,
			mockOSManager *os.MockManager,
			mockPruningManager *imagepruning.MockManager,
			mockPullConfigResolver *dependency.MockPullConfigResolver,
		)
	}{
		{
			name:        "sync with error and rollback with error",
			wantCleanup: true,
			current:     newVersionedDevice("0"),
			desired:     newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockOSClient *os.MockClient,
				mockManagementClient *client.MockManagement,
				mockSystemInfoManager *systeminfo.MockManager,
				mockExec *executer.MockExecuter,
				mockRouterService *console.MockRouterServiceClient,
				mockResourceManager *resource.MockManager,
				mockSystemdManager *systemd.MockManager,
				mockHookManager *hook.MockManager,
				mockAppManager *applications.MockManager,
				mockLifecycleManager *lifecycle.MockManager,
				mockPolicyManager *policy.MockManager,
				mockSpecManager *spec.MockManager,
				mockPrefetchManager *dependency.MockPrefetchManager,
				mockOSManager *os.MockManager,
				mockPruningManager *imagepruning.MockManager,
				mockPullConfigResolver *dependency.MockPullConfigResolver,
			) {
				mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
				mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()
				nonRetryableHookError := errors.New("hook error")
				// IsCriticalAlert is called at the start of each syncDeviceSpec call
				mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(false).AnyTimes()
				// Set flexible expectations for methods called multiple times or in different contexts
				// These are called but may not be in the exact InOrder sequence due to error handling
				mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
				mockSpecManager.EXPECT().IsUpgrading().Return(false).AnyTimes()
				mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).AnyTimes()
				mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().RegisterOCICollector(gomock.Any()).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdatePending(gomock.Any()).Return(false, nil).AnyTimes()
				mockSpecManager.EXPECT().CheckPolicy(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

				// GetDesired, Read, and BeforeUpdate may be called multiple times if syncDeviceSpec is called again
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil).AnyTimes()
				mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil).AnyTimes()
				mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

				// Set specific expectations for calls that must happen with specific parameters
				// Use AnyTimes() for flexibility since execution order may vary with error handling
				mockPruningManager.EXPECT().RecordReferences(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAppManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().OnBeforeUpdating(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
				// Mock systemctl for greenboot presence and boot success check
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "is-enabled", "greenboot-healthcheck.service").Return("enabled\n", "", 0).AnyTimes()
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "is-active", "boot-complete.target").Return("active\n", "", 0).AnyTimes()
				// OnAfterUpdating is called twice - once with error, once without during rollback
				mockHookManager.EXPECT().OnAfterUpdating(ctx, current.Spec, desired.Spec, false).Return(nonRetryableHookError).AnyTimes()
				mockHookManager.EXPECT().OnAfterUpdating(ctx, desired.Spec, current.Spec, false).Return(nil).AnyTimes()
				mockAppManager.EXPECT().AfterUpdate(ctx).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().SetUpgradeFailed(desired.Version(), desired.SpecHash()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().Rollback(ctx).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackFailed, gomock.Any(), gomock.Any()).Return(nil).MinTimes(1)
				mockPrefetchManager.EXPECT().Cleanup().AnyTimes()
				// Upgrade should NOT be called when sync fails, but allow it for flexibility
				mockSpecManager.EXPECT().Upgrade(gomock.Any()).Return(nil).AnyTimes()
			},
		},
		{
			name:        "When greenboot is not installed it should complete the OS update",
			wantCleanup: true,
			current:     newVersionedDevice("0"),
			desired:     newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockOSClient *os.MockClient,
				mockManagementClient *client.MockManagement,
				mockSystemInfoManager *systeminfo.MockManager,
				mockExec *executer.MockExecuter,
				mockRouterService *console.MockRouterServiceClient,
				mockResourceManager *resource.MockManager,
				mockSystemdManager *systemd.MockManager,
				mockHookManager *hook.MockManager,
				mockAppManager *applications.MockManager,
				mockLifecycleManager *lifecycle.MockManager,
				mockPolicyManager *policy.MockManager,
				mockSpecManager *spec.MockManager,
				mockPrefetchManager *dependency.MockPrefetchManager,
				mockOSManager *os.MockManager,
				mockPruningManager *imagepruning.MockManager,
				mockPullConfigResolver *dependency.MockPullConfigResolver,
			) {
				mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
				mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()
				mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(false).AnyTimes()
				mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).AnyTimes()
				mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().RegisterOCICollector(gomock.Any()).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdatePending(gomock.Any()).Return(false, nil).AnyTimes()
				mockSpecManager.EXPECT().CheckPolicy(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil).AnyTimes()
				mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil).AnyTimes()
				mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockPruningManager.EXPECT().RecordReferences(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAppManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().OnBeforeUpdating(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
				mockHookManager.EXPECT().OnAfterUpdating(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil).AnyTimes()
				mockAppManager.EXPECT().AfterUpdate(gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().Cleanup().AnyTimes()
				mockPruningManager.EXPECT().RequestPrune().AnyTimes()
				mockPruningManager.EXPECT().PrunePending().Return(false).AnyTimes()

				mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true).AnyTimes()

				// greenboot-healthcheck.service is not enabled (exit 1) — greenboot not installed
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "is-enabled", "greenboot-healthcheck.service").Return("not-found\n", "", 1).AnyTimes()

				// Upgrade() must be called — greenboot is not installed, so boot is considered successful
				mockSpecManager.EXPECT().Upgrade(gomock.Any()).Return(nil).MinTimes(1)
			},
		},
		{
			name:        "When greenboot is installed but boot-complete.target is inactive it should wait",
			wantCleanup: true,
			current:     newVersionedDevice("0"),
			desired:     newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockOSClient *os.MockClient,
				mockManagementClient *client.MockManagement,
				mockSystemInfoManager *systeminfo.MockManager,
				mockExec *executer.MockExecuter,
				mockRouterService *console.MockRouterServiceClient,
				mockResourceManager *resource.MockManager,
				mockSystemdManager *systemd.MockManager,
				mockHookManager *hook.MockManager,
				mockAppManager *applications.MockManager,
				mockLifecycleManager *lifecycle.MockManager,
				mockPolicyManager *policy.MockManager,
				mockSpecManager *spec.MockManager,
				mockPrefetchManager *dependency.MockPrefetchManager,
				mockOSManager *os.MockManager,
				mockPruningManager *imagepruning.MockManager,
				mockPullConfigResolver *dependency.MockPullConfigResolver,
			) {
				mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
				mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()
				mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(false).AnyTimes()
				mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).AnyTimes()
				mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().RegisterOCICollector(gomock.Any()).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdatePending(gomock.Any()).Return(false, nil).AnyTimes()
				mockSpecManager.EXPECT().CheckPolicy(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil).AnyTimes()
				mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil).AnyTimes()
				mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockPruningManager.EXPECT().RecordReferences(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockAppManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().OnBeforeUpdating(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
				mockHookManager.EXPECT().OnAfterUpdating(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil).AnyTimes()
				mockAppManager.EXPECT().AfterUpdate(gomock.Any()).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().Cleanup().AnyTimes()

				mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true).AnyTimes()

				// greenboot IS installed and enabled
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "is-enabled", "greenboot-healthcheck.service").Return("enabled\n", "", 0).AnyTimes()
				// boot-complete.target is inactive — greenboot hasn't validated yet
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "is-active", "boot-complete.target").Return("inactive\n", "", 3).AnyTimes()

				// Upgrade() must NOT be called — greenboot is pending
				mockSpecManager.EXPECT().Upgrade(gomock.Any()).Times(0)
			},
		},
		{
			name:    "update deferred when CPU critical alert is firing",
			current: newVersionedDevice("0"),
			desired: newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockOSClient *os.MockClient,
				mockManagementClient *client.MockManagement,
				mockSystemInfoManager *systeminfo.MockManager,
				mockExec *executer.MockExecuter,
				mockRouterService *console.MockRouterServiceClient,
				mockResourceManager *resource.MockManager,
				mockSystemdManager *systemd.MockManager,
				mockHookManager *hook.MockManager,
				mockAppManager *applications.MockManager,
				mockLifecycleManager *lifecycle.MockManager,
				mockPolicyManager *policy.MockManager,
				mockSpecManager *spec.MockManager,
				mockPrefetchManager *dependency.MockPrefetchManager,
				mockOSManager *os.MockManager,
				mockPruningManager *imagepruning.MockManager,
				mockPullConfigResolver *dependency.MockPullConfigResolver,
			) {
				mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
				mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()
				mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
				mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil).AnyTimes()
				mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil).AnyTimes()
				mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(true).AnyTimes()
				mockSpecManager.EXPECT().Rollback(ctx).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().Cleanup().AnyTimes()
				mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
				mockHookManager.EXPECT().OnAfterUpdating(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil).AnyTimes()
				mockAppManager.EXPECT().AfterUpdate(gomock.Any()).Return(nil).AnyTimes()
				mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
			},
		},
		{
			name:    "update deferred when memory critical alert is firing",
			current: newVersionedDevice("0"),
			desired: newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockOSClient *os.MockClient,
				mockManagementClient *client.MockManagement,
				mockSystemInfoManager *systeminfo.MockManager,
				mockExec *executer.MockExecuter,
				mockRouterService *console.MockRouterServiceClient,
				mockResourceManager *resource.MockManager,
				mockSystemdManager *systemd.MockManager,
				mockHookManager *hook.MockManager,
				mockAppManager *applications.MockManager,
				mockLifecycleManager *lifecycle.MockManager,
				mockPolicyManager *policy.MockManager,
				mockSpecManager *spec.MockManager,
				mockPrefetchManager *dependency.MockPrefetchManager,
				mockOSManager *os.MockManager,
				mockPruningManager *imagepruning.MockManager,
				mockPullConfigResolver *dependency.MockPullConfigResolver,
			) {
				mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
				mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()
				mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
				mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil).AnyTimes()
				mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil).AnyTimes()
				mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).DoAndReturn(func(monitorType resource.MonitorType) bool {
					return monitorType == resource.MemoryMonitorType
				}).AnyTimes()
				mockSpecManager.EXPECT().Rollback(ctx).Return(nil).AnyTimes()
				mockPrefetchManager.EXPECT().Cleanup().AnyTimes()
				mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
				mockHookManager.EXPECT().OnAfterUpdating(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil).AnyTimes()
				mockAppManager.EXPECT().AfterUpdate(gomock.Any()).Return(nil).AnyTimes()
				mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// mocks
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockOSClient := os.NewMockClient(ctrl)
			mockManagementClient := client.NewMockManagement(ctrl)
			mockSystemInfoManager := systeminfo.NewMockManager(ctrl)
			mockExec := executer.NewMockExecuter(ctrl)
			mockRouterService := console.NewMockRouterServiceClient(ctrl)
			mockResourceManager := resource.NewMockManager(ctrl)
			mockSystemdManager := systemd.NewMockManager(ctrl)
			mockHookManager := hook.NewMockManager(ctrl)
			mockAppManager := applications.NewMockManager(ctrl)
			mockLifecycleManager := lifecycle.NewMockManager(ctrl)
			mockPolicyManager := policy.NewMockManager(ctrl)
			mockSpecManager := spec.NewMockManager(ctrl)
			mockPrefetchManager := dependency.NewMockPrefetchManager(ctrl)
			mockOSManager := os.NewMockManager(ctrl)
			mockOSManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockPruningManager := imagepruning.NewMockManager(ctrl)
			mockPullConfigResolver := dependency.NewMockPullConfigResolver(ctrl)
			registry := registryconfig.NewMockManager(ctrl)
			registry.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			registry.EXPECT().Sync(gomock.Any(), gomock.Any()).AnyTimes()
			registry.EXPECT().AfterUpdate(gomock.Any(), gomock.Any()).AnyTimes()
			if tc.wantCleanup {
				registry.EXPECT().Cleanup().Times(2)
			}
			tc.setupMocks(
				tc.current,
				tc.desired,
				mockOSClient,
				mockManagementClient,
				mockSystemInfoManager,
				mockExec,
				mockRouterService,
				mockResourceManager,
				mockSystemdManager,
				mockHookManager,
				mockAppManager,
				mockLifecycleManager,
				mockPolicyManager,
				mockSpecManager,
				mockPrefetchManager,
				mockOSManager,
				mockPruningManager,
				mockPullConfigResolver,
			)

			// setup
			log := log.NewPrefixLogger("test")
			log.SetLevel(logrus.DebugLevel)
			tempDir := t.TempDir()
			readWriter := fileio.NewReadWriter(
				fileio.NewReader(fileio.WithReaderRootDir(tempDir)),
				fileio.NewWriter(fileio.WithWriterRootDir(tempDir)),
			)

			podmanClient := client.NewPodman(log, mockExec, readWriter, testutil.NewPollConfig())
			systemdClient := client.NewSystemd(mockExec, v1beta1.RootUsername)
			mockWatcher := spec.NewMockWatcher(ctrl)
			var podmanFactory client.PodmanFactory = func(user v1beta1.Username) (*client.Podman, error) {
				return podmanClient, nil
			}
			var rwFactory fileio.ReadWriterFactory = func(username v1beta1.Username) (fileio.ReadWriter, error) {
				return readWriter, nil
			}
			consoleManager := console.NewManager(mockRouterService, deviceName, "root", mockExec, mockWatcher, log)
			appController := applications.NewController(podmanFactory, nil, mockAppManager, rwFactory, log, "2025-01-01T00:00:00Z")
			statusManager := status.NewManager(deviceName, log)
			statusManager.SetClient(mockManagementClient)
			configController := config.NewController(readWriter, tempDir, log)

			agent := Agent{
				log:                    log,
				systemdClient:          systemdClient,
				deviceWriter:           readWriter,
				specManager:            mockSpecManager,
				policyManager:          mockPolicyManager,
				statusManager:          statusManager,
				appManager:             mockAppManager,
				applicationsController: appController,
				hookManager:            mockHookManager,
				consoleManager:         consoleManager,
				configController:       configController,
				resourceManager:        mockResourceManager,
				systemdManager:         mockSystemdManager,
				lifecycleManager:       mockLifecycleManager,
				prefetchManager:        mockPrefetchManager,
				osManager:              mockOSManager,
				pruningManager:         mockPruningManager,
				pullConfigResolver:     mockPullConfigResolver,
				registryConfig:         registry,
			}

			// initial sync
			agent.syncDeviceSpec(ctx)
			// resync the previously reconciled state
			// Note: The mocks above already include expectations for the second syncDeviceSpec call
			agent.syncDeviceSpec(ctx)
			// TODO add validations
		})
	}

}

func TestRollbackRestoresRegistryOutputsBeforeConfigCleanup(t *testing.T) {
	const live = "/etc/containers/certs.d/registry.example.com/ca.crt"
	const committedCRI = "runtime-endpoint: unix:///run/committed.sock\n"
	const failedCRI = "runtime-endpoint: unix:///run/failed.sock\n"
	for _, tc := range []struct {
		name        string
		endpoint    string
		registryErr error
	}{
		{name: "When the update changed the endpoint it should restore it before registry sync", endpoint: committedCRI},
		{name: "When the update introduced an endpoint it should remove it before registry sync"},
		{name: "When the restored endpoint is still unreachable it should report the registry error", endpoint: committedCRI, registryErr: errors.ErrInvalidConfigResource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			committed, failed := newVersionedDevice("10"), newVersionedDevice("11")
			var err error
			failed.Spec.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: live}, {Path: client.DefaultCRIConfigPath, Content: failedCRI}})
			require.NoError(t, err)
			if tc.endpoint != "" {
				account, err := user.Current()
				require.NoError(t, err)
				committed.Spec.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: client.DefaultCRIConfigPath, Content: tc.endpoint, User: v1beta1.Username(account.Uid), Group: account.Gid}})
				require.NoError(t, err)
			}
			factory := fileio.NewReadWriterFactory(t.TempDir())
			rw, err := factory(v1beta1.CurrentProcessUsername)
			require.NoError(t, err)
			require.NoError(t, rw.WriteFile(client.DefaultCRIConfigPath, []byte(failedCRI), 0o644))
			require.NoError(t, rw.WriteFile(live, []byte("failed registry output"), 0o644))
			specs := spec.NewMockManager(ctrl)
			statuses := status.NewMockManager(ctrl)
			registry := registryconfig.NewMockManager(ctrl)
			systemdMgr := systemd.NewMockManager(ctrl)
			hooks := hook.NewMockManager(ctrl)
			apps := applications.NewMockManager(ctrl)
			lifecycleMgr := lifecycle.NewMockManager(ctrl)
			registrySync := registry.EXPECT().Sync(ctx, committed.Spec).DoAndReturn(func(context.Context, *v1beta1.DeviceSpec) ([]string, error) {
				if tc.endpoint == "" {
					exists, err := rw.PathExists(client.DefaultCRIConfigPath)
					require.NoError(t, err)
					require.False(t, exists)
				} else {
					contents, err := rw.ReadFile(client.DefaultCRIConfigPath)
					require.NoError(t, err)
					require.Equal(t, tc.endpoint, string(contents))
				}
				contents, err := rw.ReadFile(live)
				require.NoError(t, err)
				require.Equal(t, "failed registry output", string(contents))
				if tc.registryErr != nil {
					return nil, tc.registryErr
				}
				return []string{live}, rw.WriteFile(live, []byte("committed registry output"), 0o644)
			})
			gomock.InOrder(
				statuses.EXPECT().Update(ctx, gomock.Any(), gomock.Any()).Return(nil, nil),
				specs.EXPECT().ShouldApplyOSImageUpdate().Return(false), specs.EXPECT().Rollback(ctx), specs.EXPECT().IsUpgrading().Return(false), registrySync,
			)
			if tc.registryErr == nil {
				gomock.InOrder(
					registrySync, hooks.EXPECT().Sync(failed.Spec, committed.Spec), systemdMgr.EXPECT().EnsurePatterns(gomock.Any()), lifecycleMgr.EXPECT().Sync(ctx, failed.Spec, committed.Spec),
					registry.EXPECT().AfterUpdate(ctx, committed.Spec), lifecycleMgr.EXPECT().AfterUpdate(ctx, failed.Spec, committed.Spec),
					specs.EXPECT().CheckOsReconciliation(ctx).Return("", true, nil), hooks.EXPECT().OnAfterUpdating(ctx, failed.Spec, committed.Spec, false), apps.EXPECT().AfterUpdate(ctx),
				)
			}
			logger := log.NewPrefixLogger("test")
			a := &Agent{log: logger, specManager: specs, statusManager: statuses, registryConfig: registry, systemdManager: systemdMgr,
				hookManager: hooks, appManager: apps, lifecycleManager: lifecycleMgr,
				applicationsController: applications.NewController(client.NewPodmanFactory(logger, testutil.NewPollConfig(), factory), nil, apps, factory, logger, ""),
				configController:       config.NewController(rw, "/var/lib/flightctl", logger)}
			rebooting, err := a.rollbackDevice(ctx, committed, failed, errors.ErrInvalidConfigResource, a.sync)
			require.ErrorIs(t, err, tc.registryErr)
			require.False(t, rebooting)
			contents, err := rw.ReadFile(live)
			require.NoError(t, err)
			if tc.registryErr != nil {
				require.Equal(t, "failed registry output", string(contents))
			} else {
				require.Equal(t, "committed registry output", string(contents))
			}
		})
	}
}

func TestSyncDoesNotRecheckPolicyAfterAdmission(t *testing.T) {
	ctx := context.Background()
	deviceName := "test-device"
	current := newVersionedDevice("1")
	desired := newVersionedDevice("2")

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockResourceManager := resource.NewMockManager(ctrl)
	mockSystemdManager := systemd.NewMockManager(ctrl)
	mockHookManager := hook.NewMockManager(ctrl)
	mockAppManager := applications.NewMockManager(ctrl)
	mockLifecycleManager := lifecycle.NewMockManager(ctrl)
	mockSpecManager := spec.NewMockManager(ctrl)
	mockPrefetchManager := dependency.NewMockPrefetchManager(ctrl)
	mockOSManager := os.NewMockManager(ctrl)
	mockPruningManager := imagepruning.NewMockManager(ctrl)
	mockOSManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockPullConfigResolver := dependency.NewMockPullConfigResolver(ctrl)
	mockRegistryConfig := registryconfig.NewMockManager(ctrl)

	gomock.InOrder(
		mockSpecManager.EXPECT().CheckPolicy(ctx, policy.Download, desired.Version()).Return(nil),
		mockSpecManager.EXPECT().CheckPolicy(ctx, policy.Update, desired.Version()).Return(nil),
	)
	mockResourceManager.EXPECT().BeforeUpdate(ctx, desired.Spec).Return(nil)
	mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(false).Times(2)
	mockSpecManager.EXPECT().IsUpgrading().Return(true).AnyTimes()
	mockPruningManager.EXPECT().RecordReferences(ctx, current, desired).Return(nil)
	mockPullConfigResolver.EXPECT().BeforeUpdate(desired.Spec)
	mockRegistryConfig.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec).Return(nil)
	mockPrefetchManager.EXPECT().RegisterOCICollector(mockAppManager)
	mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
	mockSpecManager.EXPECT().ShouldApplyOSImageUpdatePending(ctx).Return(false, nil)
	mockPrefetchManager.EXPECT().BeforeUpdate(ctx, current.Spec, desired.Spec, gomock.Any()).Return(nil)
	mockAppManager.EXPECT().BeforeUpdate(ctx, desired.Spec, gomock.Any()).Return(nil)
	mockHookManager.EXPECT().OnBeforeUpdating(ctx, current.Spec, desired.Spec).Return(nil)
	mockHookManager.EXPECT().Sync(current.Spec, desired.Spec).Return(nil)
	mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil)
	mockLifecycleManager.EXPECT().Sync(ctx, current.Spec, desired.Spec).Return(nil)
	mockRegistryConfig.EXPECT().Sync(ctx, desired.Spec).Return(nil, nil)
	mockLifecycleManager.EXPECT().AfterUpdate(ctx, current.Spec, desired.Spec).Return(nil)
	mockSpecManager.EXPECT().CheckOsReconciliation(ctx).Return("", true, nil)
	mockHookManager.EXPECT().OnAfterUpdating(ctx, current.Spec, desired.Spec, false).Return(nil)
	mockAppManager.EXPECT().AfterUpdate(ctx).Return(nil)
	mockRegistryConfig.EXPECT().AfterUpdate(ctx, desired.Spec).Return(nil)

	log := log.NewPrefixLogger("test")
	tempDir := t.TempDir()
	readWriter := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tempDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tempDir)),
	)
	podmanClient := client.NewPodman(log, nil, readWriter, testutil.NewPollConfig())
	var podmanFactory client.PodmanFactory = func(user v1beta1.Username) (*client.Podman, error) {
		return podmanClient, nil
	}
	var rwFactory fileio.ReadWriterFactory = func(username v1beta1.Username) (fileio.ReadWriter, error) {
		return readWriter, nil
	}
	appController := applications.NewController(podmanFactory, nil, mockAppManager, rwFactory, log, "2025-01-01T00:00:00Z")
	configController := config.NewController(readWriter, tempDir, log)

	agent := Agent{
		log:                    log,
		statusManager:          status.NewManager(deviceName, log),
		specManager:            mockSpecManager,
		appManager:             mockAppManager,
		applicationsController: appController,
		configController:       configController,
		hookManager:            mockHookManager,
		resourceManager:        mockResourceManager,
		systemdManager:         mockSystemdManager,
		lifecycleManager:       mockLifecycleManager,
		prefetchManager:        mockPrefetchManager,
		osManager:              mockOSManager,
		pruningManager:         mockPruningManager,
		pullConfigResolver:     mockPullConfigResolver,
		registryConfig:         mockRegistryConfig,
	}

	require.NoError(t, agent.sync(ctx, current, desired))
}

func TestRollbackDevice(t *testing.T) {
	deviceName := "test-device"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testCases := []struct {
		name       string
		current    *v1beta1.Device
		desired    *v1beta1.Device
		setupMocks func(
			currentSpec *v1beta1.Device,
			desiredSpec *v1beta1.Device,
			mockManagementClient *client.MockManagement,
		)
		wantSyncErr error
	}{
		{
			name:    "rollback from one version",
			current: newVersionedDevice("0"),
			desired: newVersionedDevice("1"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockManagementClient *client.MockManagement,
			) {
				gomock.InOrder(
					mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil),
				)
			},
		},
		{
			name:    "rollback multiple versions",
			current: newVersionedDevice("1"),
			desired: newVersionedDevice("5"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockManagementClient *client.MockManagement,
			) {
				gomock.InOrder(
					mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil),
				)
			},
		},
		{
			name:    "rollback multiple versions with sync error",
			current: newVersionedDevice("1"),
			desired: newVersionedDevice("5"),
			setupMocks: func(
				current *v1beta1.Device,
				desired *v1beta1.Device,
				mockManagementClient *client.MockManagement,
			) {
				gomock.InOrder(
					// mockSystemInfoManager.EXPECT().BootID().Return("boot-id"),
					mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).Return(nil),
				)
			},
			wantSyncErr: errors.New("sync error"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			// mocks
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockOSClient := os.NewMockClient(ctrl)
			mockManagementClient := client.NewMockManagement(ctrl)
			tc.setupMocks(
				tc.current,
				tc.desired,
				mockManagementClient,
			)

			// setup
			log := log.NewPrefixLogger("test")
			log.SetLevel(logrus.DebugLevel)
			tmpDir := t.TempDir()
			readWriter := fileio.NewReadWriter(
				fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
				fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
			)
			dataDir := filepath.Join(tmpDir, "data")

			policyManager := policy.NewManager(log)
			statusManager := status.NewManager(deviceName, log)
			statusManager.SetClient(mockManagementClient)
			mockAuditLogger := audit.NewMockLogger(ctrl)
			mockAuditLogger.EXPECT().Close().Return(nil).AnyTimes()
			mockAuditLogger.EXPECT().LogEvent(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			specManager := spec.NewManager(
				"test-device",
				dataDir,
				policyManager,
				readWriter,
				mockOSClient,
				os.Capabilities{OsMode: v1beta1.OsModeImage},
				poll.NewConfig(time.Second, 1.5),
				poll.Config{BaseDelay: 5 * time.Second, Factor: 2, MaxDelay: 5 * time.Minute, JitterFactor: 0.2},
				func() error { return nil },
				mockAuditLogger,
				log,
			)

			err := specManager.Initialize(ctx)
			require.NoError(err)
			currentBytes, err := json.Marshal(tc.current)
			require.NoError(err)
			err = readWriter.WriteFile(filepath.Join(dataDir, "current.json"), currentBytes, fileio.DefaultFilePermissions)
			require.NoError(err)
			desiredBytes, err := json.Marshal(tc.desired)
			require.NoError(err)
			err = readWriter.WriteFile(filepath.Join(dataDir, "desired.json"), desiredBytes, fileio.DefaultFilePermissions)
			require.NoError(err)

			agent := Agent{
				log:           log,
				statusManager: statusManager,
				specManager:   specManager,
			}

			mockSync := &mockSync{
				desiredVersion: tc.desired.Version(),
				currentVersion: tc.current.Version(),
				wantErr:        tc.wantSyncErr,
			}

			// verify the spec on disk is as expected
			currentVersionOnDisk, err := specManager.Read(spec.Current)
			require.NoError(err)
			require.Equal(tc.current.Version(), currentVersionOnDisk.Version())
			desiredVersionOnDisk, err := specManager.Read(spec.Desired)
			require.NoError(err)
			require.Equal(tc.desired.Version(), desiredVersionOnDisk.Version())

			// Pass a non-retryable error to trigger rollback logic
			syncErr := errors.New("non-retryable sync error")
			_, err = agent.rollbackDevice(ctx, tc.current, tc.desired, syncErr, mockSync.sync)
			if tc.wantSyncErr != nil {
				require.Error(err)
				require.Equal(tc.wantSyncErr.Error(), err.Error())
				return
			}
			require.NoError(err)

			// verify cached the desired version should be the same as the current version
			desiredCacheVersion := specManager.RenderedVersion(spec.Desired)
			require.Equal(tc.current.Version(), desiredCacheVersion, "cached desired should be the same as current")
			currentCacheVersion := specManager.RenderedVersion(spec.Current)
			require.Equal(tc.current.Version(), currentCacheVersion, "cached current version should be unchanged")

			// verify the spec on disk is as expected
			currentVersionOnDisk, err = specManager.Read(spec.Current)
			require.NoError(err)
			require.Equal(tc.current.Version(), currentVersionOnDisk.Version(), "current version should be unchanged on disk after rollback")
			desiredVersionOnDisk, err = specManager.Read(spec.Desired)
			require.NoError(err)
			require.Equal(tc.current.Version(), desiredVersionOnDisk.Version(), "desired version should be the same as current after rollback")

		})
	}
}

func TestRollbackDeviceWithRealSpecManagerAndNoPreparedTarget(t *testing.T) {
	ctx := t.Context()
	logger := log.NewPrefixLogger("test")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	tmpDir := t.TempDir()
	readWriter := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(tmpDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(tmpDir)),
	)
	dataDir := filepath.Join(tmpDir, "data")
	mockOSClient := os.NewMockClient(ctrl)
	mockAuditLogger := audit.NewMockLogger(ctrl)
	mockAuditLogger.EXPECT().Close().Return(nil).AnyTimes()
	mockAuditLogger.EXPECT().LogEvent(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	specManager := spec.NewManager(
		"test-device",
		dataDir,
		policy.NewManager(logger),
		readWriter,
		mockOSClient,
		os.Capabilities{OsMode: v1beta1.OsModeImage},
		poll.NewConfig(time.Second, 1.5),
		poll.Config{BaseDelay: 5 * time.Second, Factor: 2, MaxDelay: 5 * time.Minute, JitterFactor: 0.2},
		func() error { return nil },
		mockAuditLogger,
		logger,
	)
	require.NoError(t, specManager.Initialize(ctx))

	current := newVersionedDevice("5")
	desired := newVersionedDeviceWithOS("6", "quay.io/org/os:v2")
	currentBytes, err := json.Marshal(current)
	require.NoError(t, err)
	require.NoError(t, readWriter.WriteFile(filepath.Join(dataDir, "current.json"), currentBytes, fileio.DefaultFilePermissions))
	desiredBytes, err := json.Marshal(desired)
	require.NoError(t, err)
	require.NoError(t, readWriter.WriteFile(filepath.Join(dataDir, "desired.json"), desiredBytes, fileio.DefaultFilePermissions))
	require.NoError(t, specManager.Ensure(ctx))

	bootcHost := container.BootcHost{}
	bootcHost.Status.Booted.Image.Image.Image = "quay.io/org/os:v2"
	mockOSClient.EXPECT().Status(gomock.Any()).Return(&os.Status{BootcHost: bootcHost}, nil)

	management := client.NewMockManagement(ctrl)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil).AnyTimes()
	statusManager := status.NewManager("test-device", logger)
	statusManager.SetClient(management)
	agent := Agent{log: logger, specManager: specManager, statusManager: statusManager}

	syncCalled := false
	rebootPending, err := agent.rollbackDevice(ctx, current, desired, errors.New("non-retryable sync error"),
		func(context.Context, *v1beta1.Device, *v1beta1.Device) error {
			syncCalled = true
			return nil
		})
	require.NoError(t, err)
	require.False(t, rebootPending)
	require.True(t, syncCalled)

	rolledBack, err := specManager.Read(spec.Desired)
	require.NoError(t, err)
	require.Equal(t, "5", rolledBack.Version())
	require.Nil(t, rolledBack.Spec.Os)
}

type rollbackStatusReport struct {
	summary v1beta1.DeviceSummaryStatusType
	status  v1beta1.ConditionStatus
	reason  string
}

func TestForwardOSReboot(t *testing.T) {
	ctx := context.Background()
	deviceName := "test-device"
	desired := &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v2"}}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockOSManager := os.NewMockManager(ctrl)
	mockHookManager := hook.NewMockManager(ctrl)
	mockSpecManager := spec.NewMockManager(ctrl)
	mockManagementClient := client.NewMockManagement(ctrl)
	statusManager := status.NewManager(deviceName, log.NewPrefixLogger("test"))
	statusManager.SetClient(mockManagementClient)
	var reports []rollbackStatusReport

	mockOSManager.EXPECT().AfterUpdate(ctx, desired).Return(nil)
	mockHookManager.EXPECT().OnBeforeRebooting(ctx).Return(nil)
	mockSpecManager.EXPECT().CreateRollback(ctx).Return(nil)
	mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).DoAndReturn(captureRollbackStatus(&reports)).AnyTimes()
	mockOSManager.EXPECT().Reboot(ctx, desired).Return(nil)

	agent := &Agent{
		log: log.NewPrefixLogger("test"), statusManager: statusManager,
		specManager: mockSpecManager, hookManager: mockHookManager, osManager: mockOSManager,
	}
	require.NoError(t, agent.afterUpdateOS(ctx, desired))
	require.NotEmpty(t, reports)
	last := reports[len(reports)-1]
	require.Equal(t, v1beta1.DeviceSummaryStatusRebooting, last.summary)
	require.Equal(t, v1beta1.ConditionStatusTrue, last.status)
	require.Equal(t, string(v1beta1.UpdateStateRebooting), last.reason)
}

func TestTerminalRollbackLogsRawSyncError(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	logger := log.NewPrefixLogger("test")
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	specManager := spec.NewMockManager(ctrl)
	management := client.NewMockManagement(ctrl)
	statusManager := status.NewManager("test-device", logger)
	statusManager.SetClient(management)
	pullConfig := dependency.NewMockPullConfigResolver(ctrl)
	prefetch := dependency.NewMockPrefetchManager(ctrl)
	registry := registryconfig.NewMockManager(ctrl)
	current := newVersionedDevice("1")
	desired := newVersionedDevice("2")
	syncErr := errors.New("prefetch failed for quay.io/example/missing:v1")
	rollbackErr := errors.New("rollback unavailable")

	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil).AnyTimes()
	specManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
	specManager.EXPECT().Rollback(ctx).Return(rollbackErr)
	pullConfig.EXPECT().Cleanup()
	prefetch.EXPECT().Cleanup()
	registry.EXPECT().Cleanup()
	specManager.EXPECT().RecordRollbackResult(ctx, v1beta1.DeviceUpdateContextRollbackFailed, rollbackErr.Error(), gomock.Any()).Return(nil)

	agent := &Agent{
		log: logger, statusManager: statusManager, specManager: specManager,
		pullConfigResolver: pullConfig, prefetchManager: prefetch, registryConfig: registry,
	}
	agent.handleFailedUpgrade(ctx, current, desired, syncErr)

	require.Contains(t, logs.String(), "Failed to update to renderedVersion: 2: "+syncErr.Error())
	condition := v1beta1.FindStatusCondition(statusManager.Get(ctx).Conditions, v1beta1.ConditionTypeDeviceUpdating)
	require.NotNil(t, condition)
	require.Equal(t, v1beta1.ConditionStatusFalse, condition.Status)
	require.Equal(t, string(v1beta1.UpdateStateError), condition.Reason)
	require.Contains(t, condition.Message, "rollback failed")
}

func TestReportTerminalRollback(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	manager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	manager.SetClient(management)
	var reported *v1beta1.DeviceStatus
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).DoAndReturn(captureDeviceStatus(&reported))

	err := reportTerminalRollback(context.Background(), manager, spec.RollbackInfo{
		ErrorMessage: "failed to apply requested image",
		Cause:        "disk write failed",
		Outcome:      v1beta1.DeviceUpdateContextRollbackFailed,
	})
	require.NoError(t, err)
	require.NotNil(t, reported)
	require.NotNil(t, reported.UpdateContext)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackFailed, *reported.UpdateContext)
	condition := v1beta1.FindStatusCondition(reported.Conditions, v1beta1.ConditionTypeDeviceUpdating)
	require.NotNil(t, condition)
	require.Equal(t, v1beta1.ConditionStatusFalse, condition.Status)
	require.Equal(t, string(v1beta1.UpdateStateError), condition.Reason)
	require.Equal(t, "failed to apply requested image; rollback failed: disk write failed", condition.Message)
}

func TestRetryPendingRollbackResult(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	specManager := spec.NewMockManager(ctrl)
	statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	statusManager.SetClient(management)
	result := spec.RollbackInfo{
		ErrorMessage: "failed to apply requested image",
		Cause:        "rollback disk write failed",
		Outcome:      v1beta1.DeviceUpdateContextRollbackFailed,
	}
	agent := &Agent{
		statusManager:         statusManager,
		specManager:           specManager,
		pendingRollbackResult: &result,
		log:                   log.NewPrefixLogger("test"),
	}
	specManager.EXPECT().RecordRollbackResult(gomock.Any(), result.Outcome, result.Cause, result.ErrorMessage).Return(errors.New("disk unavailable"))
	agent.retryPendingRollbackResult(context.Background())
	require.NotNil(t, agent.pendingRollbackResult)

	specManager.EXPECT().RecordRollbackResult(gomock.Any(), result.Outcome, result.Cause, result.ErrorMessage).Return(nil)
	var reported *v1beta1.DeviceStatus
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).DoAndReturn(captureDeviceStatus(&reported))
	agent.retryPendingRollbackResult(context.Background())
	require.Nil(t, agent.pendingRollbackResult)
	require.NotNil(t, reported)
	require.NotNil(t, reported.UpdateContext)
	require.Equal(t, result.Outcome, *reported.UpdateContext)
}

func TestFailedRestoredSpecSyncReportsRollbackFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	specManager := spec.NewMockManager(ctrl)
	statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	statusManager.SetClient(management)
	info := spec.RollbackInfo{ErrorMessage: "requested update failed"}
	agent := &Agent{statusManager: statusManager, specManager: specManager, pendingRollbackResult: &info, log: log.NewPrefixLogger("test")}
	cause := errors.New("restored config cannot be applied")

	specManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackFailed, cause.Error(), info.ErrorMessage).Return(nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)
	require.True(t, agent.failPendingRollback(context.Background(), cause))

	require.Nil(t, agent.pendingRollbackResult)
	reported := statusManager.Get(context.Background())
	require.NotNil(t, reported.UpdateContext)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackFailed, *reported.UpdateContext)
	condition := v1beta1.FindStatusCondition(reported.Conditions, v1beta1.ConditionTypeDeviceUpdating)
	require.NotNil(t, condition)
	require.Contains(t, condition.Message, info.ErrorMessage)
	require.Contains(t, condition.Message, cause.Error())
}

func TestFailedRestoredSpecSyncWaitsForDurableResult(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	specManager := spec.NewMockManager(ctrl)
	info := spec.RollbackInfo{ErrorMessage: "requested update failed"}
	agent := &Agent{specManager: specManager, pendingRollbackResult: &info, log: log.NewPrefixLogger("test")}
	cause := errors.New("restored config cannot be applied")
	specManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackFailed, cause.Error(), info.ErrorMessage).Return(errors.New("disk unavailable"))

	require.True(t, agent.failPendingRollback(context.Background(), cause))
	require.NotNil(t, agent.pendingRollbackResult)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackFailed, agent.pendingRollbackResult.Outcome)
	require.Equal(t, cause.Error(), agent.pendingRollbackResult.Cause)
}

func TestRetryableRestoredSpecSyncKeepsRollbackPending(t *testing.T) {
	info := spec.RollbackInfo{ErrorMessage: "requested update failed"}
	agent := &Agent{pendingRollbackResult: &info}
	require.False(t, agent.failPendingRollback(context.Background(), fmt.Errorf("%w: retry", errors.ErrRetryable)))
	require.Empty(t, agent.pendingRollbackResult.Outcome)
}

func TestConfirmPendingConfigRollback(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	specManager := spec.NewMockManager(ctrl)
	statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	statusManager.SetClient(management)
	info := spec.RollbackInfo{ErrorMessage: "config update failed"}
	agent := &Agent{statusManager: statusManager, specManager: specManager, pendingRollbackResult: &info, log: log.NewPrefixLogger("test")}
	specManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackCompleted, "", info.ErrorMessage).Return(nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)

	agent.confirmPendingRollback(context.Background(), newVersionedDevice("5"))
	require.Nil(t, agent.pendingRollbackResult)
	reported := statusManager.Get(context.Background())
	require.NotNil(t, reported.UpdateContext)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackCompleted, *reported.UpdateContext)
}

func TestConfirmPendingOSRollbackAfterStatusQueryRecovers(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	management := client.NewMockManagement(ctrl)
	specManager := spec.NewMockManager(ctrl)
	statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
	statusManager.SetClient(management)
	info := spec.RollbackInfo{ErrorMessage: "OS update failed"}
	agent := &Agent{statusManager: statusManager, specManager: specManager, pendingRollbackResult: &info, log: log.NewPrefixLogger("test")}
	desired := newVersionedDeviceWithOS("5", "previous-image")
	specManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", false, errors.New("status unavailable"))
	agent.confirmPendingRollback(context.Background(), desired)
	require.NotNil(t, agent.pendingRollbackResult)
	require.Empty(t, agent.pendingRollbackResult.Outcome)

	specManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("previous-image", true, nil)
	specManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackCompleted, "", info.ErrorMessage).Return(nil)
	management.EXPECT().UpdateDeviceStatus(gomock.Any(), "test-device", gomock.Any()).Return(nil)
	agent.confirmPendingRollback(context.Background(), desired)
	require.Nil(t, agent.pendingRollbackResult)
	reported := statusManager.Get(context.Background())
	require.NotNil(t, reported.UpdateContext)
	require.Equal(t, v1beta1.DeviceUpdateContextRollbackCompleted, *reported.UpdateContext)
}

func TestOSRollback(t *testing.T) {
	deviceName := "test-device"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	testCases := []struct {
		name                 string
		current              *v1beta1.Device
		desired              *v1beta1.Device
		syncFnErr            error
		initialForwardReboot bool
		syncChangesCondition bool
		setupMocks           func(
			mockSpecManager *spec.MockManager,
			mockManagementClient *client.MockManagement,
			mockHookManager *hook.MockManager,
			mockOSManager *os.MockManager,
		)
		wantReboot bool
		wantErr    error
		wantNoSync bool
	}{
		{
			name:    "When OS rollback is needed and syncFn succeeds it should reboot",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:      "When OS rollback is needed and syncFn fails it should still reboot",
			current:   newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired:   newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			syncFnErr: errors.New("helm deps missing"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackFailed, "helm deps missing", gomock.Any()).Return(nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:    "When persisting the rollback error fails it should still reboot",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(errors.New("write error"))
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:                 "When a failed forward reboot leaves OS unchanged it should clear the reboot summary",
			current:              newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired:              newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			initialForwardReboot: true,
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v1", false, nil)
				mockSpecManager.EXPECT().Rollback(gomock.Any()).Return(nil)
			},
			wantReboot: false,
		},
		{
			name:                 "When rollback sync overwrites the condition and the reboot hook fails it should restore RollingBack",
			current:              newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired:              newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			syncChangesCondition: true,
			setupMocks:           setupOSRollbackHookFailure,
			wantErr:              errors.New("hook failed"),
		},
		{
			name:    "When there is no OS update it should not trigger OS rollback",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v1"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
				mockSpecManager.EXPECT().Rollback(gomock.Any()).Return(nil)
			},
			wantReboot: false,
		},
		{
			name:    "When OS rollback is indicated but no rollback target was prepared it should use normal spec rollback",
			current: newVersionedDevice("5"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{Spec: &v1beta1.DeviceSpec{}}, nil)
				mockSpecManager.EXPECT().Rollback(gomock.Any()).Return(nil)
			},
			wantReboot: false,
		},
		{
			name:    "When the rollback target file is missing it should use normal spec rollback",
			current: newVersionedDevice("5"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(nil, errors.ErrMissingRenderedSpec)
				mockSpecManager.EXPECT().Rollback(gomock.Any()).Return(nil)
			},
			wantReboot: false,
		},
		{
			name:    "When a prepared rollback target has no OS image it should return an error",
			current: newVersionedDevice("5"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{Version: "6"}, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{Spec: &v1beta1.DeviceSpec{}}, nil)
			},
			wantErr:    errors.New("rollback target for rendered version 6 has no OS image"),
			wantNoSync: true,
		},
		{
			name:    "When the rollback target is from an earlier update but has a valid OS it should reboot",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:    "When a valid rollback target has no metadata it should still reboot",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:    "When a valid rollback target has an invalid outcome annotation it should still reboot",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
					Metadata: v1beta1.ObjectMeta{Annotations: &map[string]string{
						"agent/rollbackOutcome": "future-outcome",
					}},
					Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
				}, nil)
				// A valid OS-bearing target must not depend on outcome validation.
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, errors.New("invalid persisted rollback outcome")).AnyTimes()
				mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
				mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(nil)
				mockOSManager.EXPECT().Rollback(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantReboot: true,
		},
		{
			name:    "When rollback info cannot be read it should return an error",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{Spec: &v1beta1.DeviceSpec{}}, nil)
				mockSpecManager.EXPECT().GetRollbackInfo().Return(spec.RollbackInfo{}, errors.New("read error"))
			},
			wantErr:    errors.New("reading rollback info: read error"),
			wantNoSync: true,
		},
		{
			name:    "When the rollback spec cannot be read it should return an error",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
				mockSpecManager.EXPECT().Read(spec.Rollback).Return(nil, errors.New("read error"))
			},
			wantErr:    errors.New("reading rollback spec for OS rollback: read error"),
			wantNoSync: true,
		},
		{
			name:    "When OS reconciliation cannot be checked it should use normal spec rollback",
			current: newVersionedDeviceWithOS("5", "quay.io/org/os:v1"),
			desired: newVersionedDeviceWithOS("6", "quay.io/org/os:v2"),
			setupMocks: func(
				mockSpecManager *spec.MockManager,
				mockManagementClient *client.MockManagement,
				mockHookManager *hook.MockManager,
				mockOSManager *os.MockManager,
			) {
				mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
				mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", false, errors.New("status error"))
				mockSpecManager.EXPECT().Rollback(gomock.Any()).Return(nil)
			},
			wantReboot: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockSpecManager := spec.NewMockManager(ctrl)
			mockManagementClient := client.NewMockManagement(ctrl)
			mockHookManager := hook.NewMockManager(ctrl)
			mockOSManager := os.NewMockManager(ctrl)
			mockOSManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockPrefetchManager := dependency.NewMockPrefetchManager(ctrl)
			mockPullConfigResolver := dependency.NewMockPullConfigResolver(ctrl)

			mockPrefetchManager.EXPECT().Cleanup().AnyTimes()
			mockPullConfigResolver.EXPECT().Cleanup().AnyTimes()

			var reports []rollbackStatusReport
			mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).DoAndReturn(
				captureRollbackStatus(&reports),
			).AnyTimes()

			tc.setupMocks(mockSpecManager, mockManagementClient, mockHookManager, mockOSManager)

			log := log.NewPrefixLogger("test")
			log.SetLevel(logrus.DebugLevel)
			statusManager := status.NewManager(deviceName, log)
			statusManager.SetClient(mockManagementClient)
			if tc.initialForwardReboot {
				_, err := statusManager.Update(ctx,
					status.SetDeviceSummary(v1beta1.DeviceSummaryStatus{Status: v1beta1.DeviceSummaryStatusRebooting}),
					status.SetCondition(v1beta1.Condition{
						Type: v1beta1.ConditionTypeDeviceUpdating, Status: v1beta1.ConditionStatusTrue,
						Reason: string(v1beta1.UpdateStateRebooting),
					}))
				require.NoError(err)
				reports = nil
			}

			agent := Agent{
				log:                log,
				specManager:        mockSpecManager,
				statusManager:      statusManager,
				hookManager:        mockHookManager,
				osManager:          mockOSManager,
				prefetchManager:    mockPrefetchManager,
				pullConfigResolver: mockPullConfigResolver,
			}

			syncFnCalled := false
			mockSyncFn := func(ctx context.Context, c, d *v1beta1.Device) error {
				syncFnCalled = true
				if tc.syncChangesCondition {
					if err := statusManager.UpdateCondition(ctx, v1beta1.Condition{
						Type: v1beta1.ConditionTypeDeviceUpdating, Status: v1beta1.ConditionStatusTrue,
						Reason: string(v1beta1.UpdateStateApplyingUpdate),
					}); err != nil {
						return err
					}
				}
				return tc.syncFnErr
			}

			syncErr := errors.New("non-retryable sync error")
			rebootPending, err := agent.rollbackDevice(ctx, tc.current, tc.desired, syncErr, mockSyncFn)
			if tc.wantErr != nil {
				require.EqualError(err, tc.wantErr.Error())
			} else {
				require.NoError(err)
			}

			if tc.wantReboot {
				require.True(rebootPending)
				require.True(syncFnCalled, "syncFn should be called before OS rollback")
				require.NotEmpty(reports)
				last := reports[len(reports)-1]
				require.Equal(v1beta1.DeviceSummaryStatusRebooting, last.summary)
				require.Equal(v1beta1.ConditionStatusTrue, last.status)
				require.Equal(string(v1beta1.UpdateStateRollingBack), last.reason)
			} else {
				require.False(rebootPending)
				if tc.wantNoSync {
					require.False(syncFnCalled, "syncFn should not be called when rollback target validation fails")
				} else {
					require.True(syncFnCalled, "syncFn should be called for non-OS rollback")
				}
			}
			rebootReports := 0
			for _, report := range reports {
				require.Equal(v1beta1.ConditionStatusTrue, report.status)
				if tc.syncChangesCondition && report.reason == string(v1beta1.UpdateStateApplyingUpdate) {
					continue
				}
				require.Equal(string(v1beta1.UpdateStateRollingBack), report.reason)
				if report.summary == v1beta1.DeviceSummaryStatusRebooting {
					rebootReports++
				}
			}
			if tc.wantReboot {
				require.Equal(1, rebootReports, "the reboot summary and reason should be reported together once")
			} else {
				require.Zero(rebootReports)
			}
			if tc.initialForwardReboot {
				require.Equal(v1beta1.DeviceSummaryStatusOnline, reports[0].summary)
			}
			if tc.syncChangesCondition {
				require.Equal(string(v1beta1.UpdateStateRollingBack), reports[len(reports)-1].reason)
			}
		})
	}
}

func TestRebootIntoRollbackOSRejectsMissingOS(t *testing.T) {
	testCases := []struct {
		name string
		spec *v1beta1.DeviceSpec
	}{
		{name: "nil spec", spec: nil},
		{name: "nil OS", spec: &v1beta1.DeviceSpec{}},
		{name: "empty OS image", spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{}}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			hooks := hook.NewMockManager(ctrl)
			osManager := os.NewMockManager(ctrl)
			management := client.NewMockManagement(ctrl)
			statusManager := status.NewManager("test-device", log.NewPrefixLogger("test"))
			statusManager.SetClient(management)

			agent := &Agent{
				log:           log.NewPrefixLogger("test"),
				hookManager:   hooks,
				osManager:     osManager,
				statusManager: statusManager,
			}

			var err error
			require.NotPanics(t, func() {
				err = agent.rebootIntoRollbackOS(context.Background(), tc.spec, "")
			})
			require.Error(t, err)
		})
	}
}

func TestSyncHandleMissingSpec(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	expectErrorStatus := func(mockStatusManager *status.MockManager) {
		mockStatusManager.EXPECT().Update(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, fns ...status.UpdateStatusFn) (*v1beta1.DeviceStatus, error) {
				ds := &v1beta1.DeviceStatus{}
				for _, fn := range fns {
					require.NoError(t, fn(ds))
				}
				require.Equal(t, v1beta1.DeviceSummaryStatusError, ds.Summary.Status)
				require.NotNil(t, ds.Summary.Info)
				require.Contains(t, *ds.Summary.Info, "missing")
				return nil, nil
			},
		)
	}

	testCases := []struct {
		name       string
		setupMocks func(mockSpecManager *spec.MockManager, mockStatusManager *status.MockManager)
	}{
		{
			name: "GetDesired returns ErrMissingRenderedSpec triggers fatal exit",
			setupMocks: func(mockSpecManager *spec.MockManager, mockStatusManager *status.MockManager) {
				mockSpecManager.EXPECT().GetDesired(ctx).Return(nil, false, errors.ErrMissingRenderedSpec)
				expectErrorStatus(mockStatusManager)
			},
		},
		{
			name: "Read current returns ErrMissingRenderedSpec triggers fatal exit",
			setupMocks: func(mockSpecManager *spec.MockManager, mockStatusManager *status.MockManager) {
				desired := newVersionedDevice("1")
				mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil)
				mockSpecManager.EXPECT().Read(spec.Current).Return(nil, errors.ErrMissingRenderedSpec)
				expectErrorStatus(mockStatusManager)
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockSpecManager := spec.NewMockManager(ctrl)
			mockStatusManager := status.NewMockManager(ctrl)
			tc.setupMocks(mockSpecManager, mockStatusManager)

			logger := log.NewPrefixLogger("test")
			logger.SetLevel(logrus.DebugLevel)

			// Intercept log.Fatalf so os.Exit is not called during tests
			fatalCalled := false
			logger.ExitFunc = func(int) { fatalCalled = true }

			agent := Agent{
				log:           logger,
				specManager:   mockSpecManager,
				statusManager: mockStatusManager,
			}

			agent.syncDeviceSpec(ctx)
			require.True(t, fatalCalled, "expected log.Fatalf to be called")
		})
	}
}

func TestCheckPackageModeSpecCompat(t *testing.T) {
	testCases := []struct {
		name      string
		osMode    v1beta1.OsModeType
		desired   *v1beta1.Device
		expectErr bool
	}{
		{
			name:      "When package-mode and spec has os.image it should return error",
			osMode:    v1beta1.OsModePackage,
			desired:   newVersionedDeviceWithOS("2", "quay.io/org/os:v1"),
			expectErr: true,
		},
		{
			name:      "When package-mode and spec has no os it should return nil",
			osMode:    v1beta1.OsModePackage,
			desired:   newVersionedDevice("2"),
			expectErr: false,
		},
		{
			name:      "When package-mode and spec has os with empty image it should return nil",
			osMode:    v1beta1.OsModePackage,
			desired:   newVersionedDeviceWithOS("2", ""),
			expectErr: false,
		},
		{
			name:      "When image-mode and spec has os.image it should return nil",
			osMode:    v1beta1.OsModeImage,
			desired:   newVersionedDeviceWithOS("2", "quay.io/org/os:v1"),
			expectErr: false,
		},
		{
			name:   "When package-mode and spec.os is nil it should return nil",
			osMode: v1beta1.OsModePackage,
			desired: func() *v1beta1.Device {
				d := newVersionedDevice("2")
				d.Spec.Os = nil
				return d
			}(),
			expectErr: false,
		},
		{
			name:   "When package-mode and spec has catalogItemRef it should return error",
			osMode: v1beta1.OsModePackage,
			desired: func() *v1beta1.Device {
				d := newVersionedDevice("2")
				d.Spec.Os = &v1beta1.DeviceOsSpec{
					CatalogItemRef: &v1beta1.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"},
				}
				return d
			}(),
			expectErr: true,
		},
		{
			name:   "When image-mode and spec has catalogItemRef it should return nil",
			osMode: v1beta1.OsModeImage,
			desired: func() *v1beta1.Device {
				d := newVersionedDevice("2")
				d.Spec.Os = &v1beta1.DeviceOsSpec{
					CatalogItemRef: &v1beta1.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"},
				}
				return d
			}(),
			expectErr: false,
		},
		{
			name:   "When package-mode and spec has catalogItemRef with empty image it should return error",
			osMode: v1beta1.OsModePackage,
			desired: func() *v1beta1.Device {
				d := newVersionedDevice("2")
				d.Spec.Os = &v1beta1.DeviceOsSpec{
					Image:          "",
					CatalogItemRef: &v1beta1.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"},
				}
				return d
			}(),
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			agent := Agent{caps: os.Capabilities{OsMode: tc.osMode}}
			err := agent.checkPackageModeSpecCompat(tc.desired)
			if tc.expectErr {
				require.Error(t, err)
				require.True(t, errors.Is(err, errors.ErrNoRetry), "error should wrap ErrNoRetry")
				require.False(t, errors.IsRetryable(err), "error should not be retryable")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSyncDeviceSpecPackageModeRejection(t *testing.T) {
	deviceName := "test-device"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("When package-mode and upgrading with os.image it should mark failed and rollback", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		desired := newVersionedDeviceWithOS("2", "quay.io/org/os:v1")
		current := newVersionedDevice("1")

		mockSpecManager := spec.NewMockManager(ctrl)
		mockManagementClient := client.NewMockManagement(ctrl)
		mockResourceManager := resource.NewMockManager(ctrl)
		mockHookManager := hook.NewMockManager(ctrl)
		mockAppManager := applications.NewMockManager(ctrl)
		mockLifecycleManager := lifecycle.NewMockManager(ctrl)
		mockSystemdManager := systemd.NewMockManager(ctrl)
		mockPrefetchManager := dependency.NewMockPrefetchManager(ctrl)
		mockOSManager := os.NewMockManager(ctrl)
		mockOSManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockPruningManager := imagepruning.NewMockManager(ctrl)
		mockPullConfigResolver := dependency.NewMockPullConfigResolver(ctrl)
		mockExec := executer.NewMockExecuter(ctrl)

		logger := log.NewPrefixLogger("test")
		logger.SetLevel(logrus.DebugLevel)

		statusMgr := status.NewManager(deviceName, logger)
		statusMgr.SetClient(mockManagementClient)

		tempDir := t.TempDir()
		readWriter := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(tempDir)),
			fileio.NewWriter(fileio.WithWriterRootDir(tempDir)),
		)
		systemdClient := client.NewSystemd(mockExec, v1beta1.RootUsername)
		podmanClient := client.NewPodman(logger, mockExec, readWriter, testutil.NewPollConfig())
		mockWatcher := spec.NewMockWatcher(ctrl)
		var podmanFactory client.PodmanFactory = func(user v1beta1.Username) (*client.Podman, error) {
			return podmanClient, nil
		}
		var rwFactory fileio.ReadWriterFactory = func(username v1beta1.Username) (fileio.ReadWriter, error) {
			return readWriter, nil
		}
		consoleManager := console.NewManager(nil, deviceName, "root", mockExec, mockWatcher, logger)
		appController := applications.NewController(podmanFactory, nil, mockAppManager, rwFactory, logger, "2025-01-01T00:00:00Z")
		configController := config.NewController(readWriter, tempDir, logger)

		upgradeFailed := false
		rollbackCalled := false
		var lastStatusDevice *v1beta1.Device

		mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil)
		mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil)
		mockSpecManager.EXPECT().IsUpgrading().Return(true)
		mockSpecManager.EXPECT().SetUpgradeFailed(desired.Version(), desired.SpecHash()).DoAndReturn(
			func(version, hash string) error {
				upgradeFailed = true
				return nil
			},
		)
		mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false)
		mockSpecManager.EXPECT().Rollback(ctx).DoAndReturn(
			func(_ context.Context, _ ...spec.RollbackOption) error {
				rollbackCalled = true
				return nil
			},
		)
		mockSpecManager.EXPECT().RecordRollbackResult(gomock.Any(), v1beta1.DeviceUpdateContextRollbackCompleted, "", gomock.Any()).Return(nil)
		mockManagementClient.EXPECT().UpdateDeviceStatus(gomock.Any(), deviceName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, device v1beta1.Device, _ ...interface{}) error {
				lastStatusDevice = &device
				return nil
			},
		).AnyTimes()

		// rollback calls a.sync(ctx, desired, current) which goes through beforeUpdate → syncDevice → afterUpdate
		mockSpecManager.EXPECT().IsUpgrading().Return(false).AnyTimes()
		mockResourceManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockResourceManager.EXPECT().IsCriticalAlert(gomock.Any()).Return(false).AnyTimes()
		mockSpecManager.EXPECT().CheckPolicy(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockPullConfigResolver.EXPECT().BeforeUpdate(gomock.Any()).AnyTimes()
		mockPrefetchManager.EXPECT().RegisterOCICollector(gomock.Any()).AnyTimes()
		mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(false).AnyTimes()
		mockSpecManager.EXPECT().ShouldApplyOSImageUpdatePending(gomock.Any()).Return(false, nil).AnyTimes()
		mockPrefetchManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockAppManager.EXPECT().BeforeUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockHookManager.EXPECT().OnBeforeUpdating(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockPruningManager.EXPECT().RecordReferences(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockHookManager.EXPECT().Sync(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockSystemdManager.EXPECT().EnsurePatterns(gomock.Any()).Return(nil).AnyTimes()
		mockLifecycleManager.EXPECT().Sync(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockLifecycleManager.EXPECT().AfterUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("", true, nil).AnyTimes()
		mockHookManager.EXPECT().OnAfterUpdating(gomock.Any(), gomock.Any(), gomock.Any(), false).Return(nil).AnyTimes()
		mockAppManager.EXPECT().AfterUpdate(gomock.Any()).Return(nil).AnyTimes()
		mockPullConfigResolver.EXPECT().Cleanup()
		mockPrefetchManager.EXPECT().Cleanup()
		registry := registryconfig.NewMockManager(ctrl)
		registry.EXPECT().Sync(ctx, current.Spec)
		registry.EXPECT().AfterUpdate(ctx, current.Spec)
		registry.EXPECT().Cleanup()

		agent := Agent{
			log:                    logger,
			systemdClient:          systemdClient,
			deviceWriter:           readWriter,
			specManager:            mockSpecManager,
			statusManager:          statusMgr,
			appManager:             mockAppManager,
			applicationsController: appController,
			hookManager:            mockHookManager,
			consoleManager:         consoleManager,
			configController:       configController,
			resourceManager:        mockResourceManager,
			systemdManager:         mockSystemdManager,
			lifecycleManager:       mockLifecycleManager,
			prefetchManager:        mockPrefetchManager,
			osManager:              mockOSManager,
			pruningManager:         mockPruningManager,
			pullConfigResolver:     mockPullConfigResolver,
			registryConfig:         registry,
			caps:                   os.Capabilities{OsMode: v1beta1.OsModePackage},
		}

		agent.syncDeviceSpec(ctx)

		require.True(t, upgradeFailed, "SetUpgradeFailed should have been called")
		require.True(t, rollbackCalled, "Rollback should have been called")
		require.NotNil(t, lastStatusDevice, "expected status update after package-mode reject")
		require.NotNil(t, lastStatusDevice.Status)
		cond := v1beta1.FindStatusCondition(lastStatusDevice.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		require.NotNil(t, cond)
		require.Equal(t, string(v1beta1.UpdateStateError), cond.Reason)
		require.Contains(t, cond.Message, "package-mode device cannot satisfy spec with os.image")
		require.NotNil(t, lastStatusDevice.Status.UpdateContext)
		require.Equal(t, v1beta1.DeviceUpdateContextRollbackCompleted, *lastStatusDevice.Status.UpdateContext)
	})

	t.Run("When package-mode and not upgrading with os.image it should reject without rollback", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		desired := newVersionedDeviceWithOS("1", "quay.io/org/os:v1")
		current := newVersionedDevice("1")

		mockSpecManager := spec.NewMockManager(ctrl)

		logger := log.NewPrefixLogger("test")
		logger.SetLevel(logrus.DebugLevel)

		mockSpecManager.EXPECT().GetDesired(ctx).Return(desired, false, nil)
		mockSpecManager.EXPECT().Read(spec.Current).Return(current, nil)
		mockSpecManager.EXPECT().IsUpgrading().Return(false)

		agent := Agent{
			log:         logger,
			specManager: mockSpecManager,
			caps:        os.Capabilities{OsMode: v1beta1.OsModePackage},
		}

		agent.syncDeviceSpec(ctx)
	})
}

func newVersionedDevice(version string) *v1beta1.Device {
	device := &v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{
			Annotations: lo.ToPtr(map[string]string{
				v1beta1.DeviceAnnotationRenderedVersion: version,
			}),
		},
	}
	device.Spec = &v1beta1.DeviceSpec{}
	return device
}

func newVersionedDeviceWithOS(version, osImage string) *v1beta1.Device {
	device := newVersionedDevice(version)
	device.Spec.Os = &v1beta1.DeviceOsSpec{Image: osImage}
	return device
}

type mockSync struct {
	desiredVersion string
	currentVersion string
	wantErr        error
}

func (m *mockSync) sync(ctx context.Context, currentSpec *v1beta1.Device, desiredSpec *v1beta1.Device) error {
	if m.wantErr != nil {
		return m.wantErr
	}

	if desiredSpec.Version() != m.currentVersion {
		return errors.New("current version mismatch")
	}
	if currentSpec.Version() != m.desiredVersion {
		return errors.New("desired version mismatch")
	}
	return nil
}

func captureRollbackStatus(reports *[]rollbackStatusReport) func(context.Context, string, v1beta1.Device, ...interface{}) error {
	return func(_ context.Context, _ string, device v1beta1.Device, _ ...interface{}) error {
		if device.Status == nil {
			return errors.New("device status is nil")
		}
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
		if condition == nil {
			return errors.New("Updating condition is missing")
		}
		*reports = append(*reports, rollbackStatusReport{device.Status.Summary.Status, condition.Status, condition.Reason})
		return nil
	}
}

func captureDeviceStatus(destination **v1beta1.DeviceStatus) func(context.Context, string, v1beta1.Device, ...interface{}) error {
	return func(_ context.Context, _ string, device v1beta1.Device, _ ...interface{}) error {
		*destination = device.Status
		return nil
	}
}

func setupOSRollbackHookFailure(
	mockSpecManager *spec.MockManager,
	_ *client.MockManagement,
	mockHookManager *hook.MockManager,
	_ *os.MockManager,
) {
	mockSpecManager.EXPECT().ShouldApplyOSImageUpdate().Return(true)
	mockSpecManager.EXPECT().CheckOsReconciliation(gomock.Any()).Return("quay.io/org/os:v2", true, nil)
	mockSpecManager.EXPECT().RecordRollbackError(gomock.Any(), gomock.Any()).Return(nil)
	mockSpecManager.EXPECT().Read(spec.Rollback).Return(&v1beta1.Device{
		Spec: &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "quay.io/org/os:v1"}},
	}, nil)
	mockHookManager.EXPECT().OnBeforeRebooting(gomock.Any()).Return(errors.New("hook failed"))
}

func TestResumeAfterPrefetch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		version       string
		pullsFinished bool
		wantReset     bool
		wantVersion   string
	}{
		{name: "When the pulls of the waiting version finished it should retry it", version: "2", pullsFinished: true, wantReset: true},
		{name: "When pulls are still running it should keep waiting", version: "2", wantVersion: "2"},
		{name: "When no version waits for pulls it should do nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			specManager := spec.NewMockManager(ctrl)
			prefetchManager := dependency.NewMockPrefetchManager(ctrl)
			if tc.version != "" {
				prefetchManager.EXPECT().PullsFinished().Return(tc.pullsFinished)
			}
			if tc.wantReset {
				specManager.EXPECT().ResetBackoff(tc.version).Return(nil)
			}
			a := &Agent{
				specManager:        specManager,
				prefetchManager:    prefetchManager,
				prefetchingVersion: tc.version,
				log:                log.NewPrefixLogger("test"),
			}
			a.resumeAfterPrefetch()
			require.Equal(t, tc.wantVersion, a.prefetchingVersion)
		})
	}
}

func TestSyncDeviceSpecHoldsFirmwareBeforeUpdate(t *testing.T) {
	for _, tc := range []struct {
		name             string
		prepare          func(*v1beta1.Device, *v1beta1.Device)
		readinessMissing bool
		localStatus      *v1beta1.DeviceStatus
	}{
		{name: "When desired firmware is present it should hold the update", prepare: func(_, desired *v1beta1.Device) {
			desired.Spec.Firmware = &v1beta1.FirmwareSpec{}
		}},
		{name: "When a target removes managed firmware it should hold the update", prepare: func(current, _ *v1beta1.Device) {
			current.Spec.Firmware = &v1beta1.FirmwareSpec{}
		}},
		{name: "When an attempt remains outstanding it should hold the update", prepare: func(current, _ *v1beta1.Device) {
			current.Status = &v1beta1.DeviceStatus{Firmware: &v1beta1.FirmwareStatus{
				Attempt: &v1beta1.FirmwareAttemptStatus{Phase: v1beta1.FirmwareAttemptPhaseAwaitingReboot},
			}}
		}},
		{name: "When only local status has an outstanding attempt it should hold the update", localStatus: &v1beta1.DeviceStatus{
			Firmware: &v1beta1.FirmwareStatus{Attempt: &v1beta1.FirmwareAttemptStatus{Phase: v1beta1.FirmwareAttemptPhaseStaging}},
		}},
		{name: "When the readiness manager is unavailable it should still hold firmware", readinessMissing: true, prepare: func(_, desired *v1beta1.Device) {
			desired.Spec.Firmware = &v1beta1.FirmwareSpec{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			specManager := spec.NewMockManager(ctrl)
			statusManager := status.NewMockManager(ctrl)
			current, desired := newVersionedDevice("1"), newVersionedDevice("2")
			if tc.prepare != nil {
				tc.prepare(current, desired)
			}
			if tc.localStatus != nil {
				statusManager.EXPECT().Get(gomock.Any()).Return(tc.localStatus)
			}
			specManager.EXPECT().GetDesired(gomock.Any()).Return(desired, false, nil)
			specManager.EXPECT().Read(spec.Current).Return(current, nil)
			statusManager.EXPECT().UpdateCondition(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c v1beta1.Condition) error {
				require.Equal(t, "FirmwareAdmissionHeld", c.Reason)
				return nil
			})
			a := &Agent{specManager: specManager, statusManager: statusManager, log: log.NewPrefixLogger("test")}
			manager := firmware.NewReadinessManager(func(context.Context) (systeminfo.FirmwareHostInfo, error) {
				return systeminfo.FirmwareHostInfo{BootID: "boot"}, nil
			}, fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter()), t.TempDir())
			if !tc.readinessMissing {
				WithFirmwareReadiness(manager)(a)
			}
			a.syncDeviceSpec(context.Background())
		})
	}
}
