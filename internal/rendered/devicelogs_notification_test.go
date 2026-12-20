package rendered

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotifyDeviceLogs_SetsKVFlagAndPublishesLogNotification(t *testing.T) {
	kv := newFakeKVStore()
	pub := &recordingPublisher{}
	vm := newTestVersionManager(kv, pub)

	orgId := uuid.New()
	require.NoError(t, vm.NotifyDeviceLogs(context.Background(), orgId, "dev"))

	assert.True(t, kv.has(vm.logsPendingKey(orgId, "dev")), "logs-pending KV flag should be set")

	last := pub.lastNotification()
	require.NotNil(t, last)
	assert.Equal(t, NotificationTypeDeviceLogs, last.Type)
	assert.Empty(t, last.RenderedVersion)
}

func TestNotifyDeviceLogs_IsIdempotent(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.New()
	require.NoError(t, vm.NotifyDeviceLogs(context.Background(), orgId, "dev"))
	require.NoError(t, vm.NotifyDeviceLogs(context.Background(), orgId, "dev"))
	assert.True(t, kv.has(vm.logsPendingKey(orgId, "dev")))
}

func TestClearDeviceLogsNotification_DeletesKVFlag(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.New()
	kv.preset(vm.logsPendingKey(orgId, "dev"), []byte("1"))

	require.NoError(t, vm.ClearDeviceLogsNotification(context.Background(), orgId, "dev"))
	assert.False(t, kv.has(vm.logsPendingKey(orgId, "dev")))
}

func TestLogsPendingKeyFormatAndSeparationFromConsole(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	assert.Equal(t, "v1/11111111-1111-1111-1111-111111111111/device/dev/logs-pending", vm.logsPendingKey(orgId, "dev"))
	assert.NotEqual(t, vm.consolePendingKey(orgId, "dev"), vm.logsPendingKey(orgId, "dev"),
		"a log session must not be able to wake a console watcher or the other way round")
}

func TestWaitForNotification_ReturnsDeviceLogsWhenKVFlagSet(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.New()
	kv.preset(vm.key(orgId, "dev"), []byte("7"))
	kv.preset(vm.logsPendingKey(orgId, "dev"), []byte("1"))

	n, got, err := vm.WaitForNotification(context.Background(), orgId, "dev", "7")
	require.NoError(t, err)
	require.True(t, got, "a notification published while nobody was waiting must not be lost")
	assert.Equal(t, NotificationTypeDeviceLogs, n.Type)
}

func TestWaitForNotification_ConsoleTakesPrecedenceOverLogsFlag(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.New()
	kv.preset(vm.key(orgId, "dev"), []byte("7"))
	kv.preset(vm.consolePendingKey(orgId, "dev"), []byte("1"))
	kv.preset(vm.logsPendingKey(orgId, "dev"), []byte("1"))

	n, got, err := vm.WaitForNotification(context.Background(), orgId, "dev", "7")
	require.NoError(t, err)
	require.True(t, got)
	assert.Equal(t, NotificationTypeConsole, n.Type,
		"the remaining logs flag is left set so the next poll still delivers it")
	assert.True(t, kv.has(vm.logsPendingKey(orgId, "dev")))
}

func TestWaitForNotification_SpecUpdateTakesPrecedenceOverLogsFlag(t *testing.T) {
	kv := newFakeKVStore()
	vm := newTestVersionManager(kv, &recordingPublisher{})

	orgId := uuid.New()
	kv.preset(vm.key(orgId, "dev"), []byte("8"))
	kv.preset(vm.logsPendingKey(orgId, "dev"), []byte("1"))

	n, got, err := vm.WaitForNotification(context.Background(), orgId, "dev", "7")
	require.NoError(t, err)
	require.True(t, got)
	assert.Equal(t, NotificationTypeSpecUpdated, n.Type)
	assert.True(t, kv.has(vm.logsPendingKey(orgId, "dev")))
}
