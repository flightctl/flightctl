package spec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestLegacyPublisherConsoleResponsePreservesQueuedUpdatePolicy(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	logger := log.NewPrefixLogger("test")
	policyManager := policy.NewManager(logger)

	future := time.Now().Add(2 * time.Hour)
	activeSchedule := &v1beta1.UpdateSchedule{
		At:                 fmt.Sprintf("%d %d * * *", future.Minute(), future.Hour()),
		StartGraceDuration: "1m",
	}
	activePolicy := &v1beta1.DeviceUpdatePolicySpec{
		DownloadSchedule: activeSchedule,
		UpdateSchedule:   activeSchedule,
	}
	activeSpec := &v1beta1.DeviceSpec{UpdatePolicy: activePolicy}
	require.NoError(policyManager.Sync(ctx, activeSpec))

	cache := newCache(logger)
	cache.current.renderedVersion = "1"
	cache.desired.renderedVersion = "1"
	queue := newQueueManager(
		defaultSpecQueueMaxSize,
		defaultSpecRequeueMaxRetries,
		defaultSpecPollConfig,
		policyManager,
		cache,
		logger,
	)
	queuedUpdate := newVersionedDevice("2")
	queuedUpdate.Spec = &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "next"}}
	queue.Add(ctx, queuedUpdate)

	blocked, available := queue.Next(ctx)
	require.False(available)
	require.Equal("2", blocked.Version())

	// An older publisher sends a successful console-only response to the
	// regular watcher. The spec handler must consume the console state without
	// replacing the active policy used by the queued update.
	legacyWatcher := newWatcher()
	consoleResponse := &v1beta1.Device{
		Metadata: v1beta1.ObjectMeta{Annotations: &map[string]string{
			v1beta1.DeviceAnnotationRenderedConsoleOnly: "true",
		}},
		Spec: &v1beta1.DeviceSpec{
			Consoles:     &[]v1beta1.DeviceConsole{{SessionID: "sess-legacy"}},
			UpdatePolicy: activePolicy,
		},
	}
	require.NoError(legacyWatcher.buffer.Push(consoleResponse))

	s := &manager{
		log:           logger,
		watcher:       legacyWatcher,
		queue:         queue,
		cache:         cache,
		policyManager: policyManager,
	}
	consumed, err := s.consumeLatest(ctx)
	require.NoError(err)
	require.True(consumed)
	require.NotNil(s.lastConsumedDevice)
	require.Equal("sess-legacy", (*s.lastConsumedDevice.Spec.Consoles)[0].SessionID)
	require.False(policyManager.IsReady(ctx, policy.Update))

	blocked, available = queue.Next(ctx)
	require.False(available)
	require.Equal("2", blocked.Version())
}

func TestGetDesiredSavesRecoveredConfigResources(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	logger := log.NewPrefixLogger("test")
	policyManager := policy.NewManager(logger)
	cache := newCache(logger)
	watcher := newWatcher()
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	const desiredPath = "desired.json"
	s := &manager{
		log:              logger,
		deviceReadWriter: rw,
		desiredPath:      desiredPath,
		cache:            cache,
		watcher:          watcher,
		queue:            newQueueManager(defaultSpecQueueMaxSize, defaultSpecRequeueMaxRetries, defaultSpecPollConfig, policyManager, cache, logger),
		policyManager:    policyManager,
	}

	previous := newVersionedDevice("1")
	previous.Spec = &v1beta1.DeviceSpec{}
	previousData, err := json.Marshal(previous)
	require.NoError(err)
	require.NoError(rw.WriteFile(desiredPath, previousData, fileio.DefaultFilePermissions))
	_, err = s.Read(Desired)
	require.NoError(err)
	cache.update(Current, previous)

	var resource v1beta1.ConfigResource
	require.NoError(resource.FromRegistryConfigResource(v1beta1.RegistryConfigResource{
		Name: "registry:quay.io", Type: v1beta1.Registry, Registry: "quay.io", Scheme: v1beta1.RegistrySchemeHTTPS,
	}))
	recovered := newVersionedDevice("2")
	recovered.Spec = &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{resource}}
	recoveredData, err := json.Marshal(recovered)
	require.NoError(err)
	require.NoError(watcher.buffer.Push(recovered))

	got, requeue, err := s.GetDesired(ctx)
	require.NoError(err)
	require.False(requeue)
	require.Equal(recovered, got)
	require.Equal("2", s.RenderedVersion(Desired))
	saved, err := rw.ReadFile(desiredPath)
	require.NoError(err)
	require.JSONEq(string(recoveredData), string(saved))
}

func TestConsumeLatestSkipsFailedVersion(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockPriorityQueue := NewMockPriorityQueue(ctrl)
	mockWatcher := NewMockWatcher(ctrl)
	log := log.NewPrefixLogger("test")

	cache := newCache(log)
	// Set current to "3" and desired to "4"
	// getRenderedVersion() will check if desired (4) is failed
	// If not failed, it returns current version ("3")
	// Then consumeLatest compares lastConsumedDevice ("5") != "3", triggering requeue check
	cache.current.renderedVersion = "3"
	cache.desired.renderedVersion = "4"

	s := &manager{
		log:                log,
		queue:              mockPriorityQueue,
		cache:              cache,
		watcher:            mockWatcher,
		lastConsumedDevice: newVersionedDevice("5"),
	}

	ctx := context.Background()

	// Mock: no new messages from watcher
	mockWatcher.EXPECT().TryPop().Return(nil, false, nil)
	// Mock: getRenderedVersion() checks if desired (4) is failed - return false
	mockPriorityQueue.EXPECT().IsFailed(int64(4), gomock.Any()).Return(false)
	// Mock: consumeLatest checks if lastConsumed (5) is failed - return true to skip requeue
	mockPriorityQueue.EXPECT().IsFailed(int64(5), gomock.Any()).Return(true)
	// Expect NO call to Add() since version 5 is failed

	consumed, err := s.consumeLatest(ctx)
	require.NoError(err)
	require.False(consumed, "consumeLatest should return false for failed versions")
}

func TestConsumeLatestRequeuesNonFailedVersion(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockPriorityQueue := NewMockPriorityQueue(ctrl)
	mockWatcher := NewMockWatcher(ctrl)
	log := log.NewPrefixLogger("test")

	cache := newCache(log)
	// Set current to "3" and desired to "4"
	cache.current.renderedVersion = "3"
	cache.desired.renderedVersion = "4"

	lastConsumedDevice := newVersionedDevice("5")
	s := &manager{
		log:                log,
		queue:              mockPriorityQueue,
		cache:              cache,
		watcher:            mockWatcher,
		lastConsumedDevice: lastConsumedDevice,
	}

	ctx := context.Background()

	// Mock: no new messages from watcher
	mockWatcher.EXPECT().TryPop().Return(nil, false, nil)
	// Mock: getRenderedVersion() checks if desired (4) is failed - return false
	mockPriorityQueue.EXPECT().IsFailed(int64(4), gomock.Any()).Return(false)
	// Mock: consumeLatest checks if lastConsumed (5) is failed - return false to allow requeue
	mockPriorityQueue.EXPECT().IsFailed(int64(5), gomock.Any()).Return(false)
	mockPriorityQueue.EXPECT().Add(ctx, lastConsumedDevice)

	consumed, err := s.consumeLatest(ctx)
	require.NoError(err)
	require.True(consumed, "consumeLatest should return true when requeuing non-failed version")
}

func TestGetDesiredSelectsNewVersionWhileUpdateIsHeld(t *testing.T) {
	ctx := t.Context()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	gates := policy.NewMockManager(ctrl)
	gates.EXPECT().IsReady(gomock.Any(), policy.Download).Return(true).AnyTimes()
	gates.EXPECT().IsReady(gomock.Any(), policy.Update).Return(false).AnyTimes()
	gates.EXPECT().Sync(ctx, gomock.Any()).Return(nil).Times(2)

	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	dataDir := "/data"
	for kind, version := range map[Type]string{Current: "10", Desired: "10", Rollback: "0"} {
		data, err := json.Marshal(newVersionedDevice(version))
		require.NoError(t, err)
		require.NoError(t, rw.WriteFile(filepath.Join(dataDir, string(kind)+".json"), data, fileio.DefaultFilePermissions))
	}
	s := NewManager("test", dataDir, gates, rw, nil, os.Capabilities{}, poll.Config{}, poll.Config{}, nil, nil, log.NewPrefixLogger("test"))
	gates.EXPECT().Sync(ctx, newVersionedDevice("10").Spec).Return(nil)
	require.NoError(t, s.Ensure(ctx))
	watcher := NewMockWatcher(ctrl)
	s.watcher = watcher
	v11, v12 := newVersionedDevice("11"), newVersionedDevice("12")
	gomock.InOrder(
		watcher.EXPECT().TryPop().Return(v11, true, nil),
		watcher.EXPECT().TryPop().Return(nil, false, nil),
		watcher.EXPECT().TryPop().Return(v12, true, nil),
		watcher.EXPECT().TryPop().Return(nil, false, nil),
	)
	for _, version := range []string{"11", "12"} {
		selected, requeue, err := s.GetDesired(ctx)
		require.NoError(t, err)
		require.False(t, requeue)
		require.Equal(t, version, selected.Version())
		require.NoError(t, s.CheckPolicy(ctx, policy.Download, version))
		require.ErrorIs(t, s.CheckPolicy(ctx, policy.Update, version), errors.ErrUpdatePolicyNotReady)
		desired, err := s.Read(Desired)
		require.NoError(t, err)
		require.Equal(t, selected, desired)
	}
	current, err := s.Read(Current)
	require.NoError(t, err)
	require.Equal(t, "10", current.Version())
	rollback, err := s.Read(Rollback)
	require.NoError(t, err)
	require.Equal(t, "0", rollback.Version())
}

func TestNewManagerTimingOptions(t *testing.T) {
	customQueue := poll.Config{BaseDelay: time.Millisecond, Factor: 1.5, MaxDelay: time.Second}

	testCases := []struct {
		name             string
		opts             []ManagerOption
		wantMinPollDelay time.Duration
		wantQueue        poll.Config
	}{
		{
			name:             "When no options are given it should use the production timing",
			wantMinPollDelay: 5 * time.Second,
			wantQueue:        poll.Config{BaseDelay: 30 * time.Second, Factor: 1.5, MaxDelay: 5 * time.Minute, JitterFactor: 0.1},
		},
		{
			name:             "When options are given it should use the overridden timing",
			opts:             []ManagerOption{WithMinPollDelay(time.Millisecond), WithQueuePollConfig(customQueue)},
			wantMinPollDelay: time.Millisecond,
			wantQueue:        customQueue,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter(fileio.WithWriterRootDir(t.TempDir())))
			logger := log.NewPrefixLogger("test")
			s := NewManager("test", ".", policy.NewManager(logger), rw, nil, os.Capabilities{}, poll.Config{}, poll.Config{}, nil, nil, logger, tt.opts...)

			require.Equal(tt.wantMinPollDelay, s.publisher.(*publisher).minPollDelay)
			require.Equal(tt.wantQueue, s.queue.(*queueManager).pollConfig)
		})
	}
}
