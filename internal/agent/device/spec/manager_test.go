package spec

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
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
