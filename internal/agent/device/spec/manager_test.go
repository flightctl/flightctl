package spec

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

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
	require.NoError(t, s.Ensure())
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
