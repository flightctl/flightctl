package spec

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/internal/agent/device/spec/audit"
	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestPrivateSpecPersistence(t *testing.T) {
	ctx := context.Background()
	logger := log.NewPrefixLogger("test")
	root := t.TempDir()
	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(root)),
		fileio.NewWriter(fileio.WithWriterRootDir(root)),
	)
	manager := &manager{
		log:              logger,
		deviceReadWriter: rw,
		desiredPath:      "desired.json",
		cache:            newCache(logger),
		privateCache:     make(map[Type]*domain.Device),
	}
	firmware := testFirmwareSpec()
	private := testPrivateDevice("1", "image-v1", firmware)

	t.Run("When writing privately it should retain firmware on private reads", func(t *testing.T) {
		require.NoError(t, manager.writePrivate(ctx, Desired, private, audit.ReasonSync))

		stored, err := manager.ReadPrivate(Desired)
		require.NoError(t, err)
		require.Equal(t, firmware, stored.Spec.Firmware)

		data, err := json.Marshal(stored)
		require.NoError(t, err)
		require.Contains(t, string(data), `"firmware"`)
	})

	t.Run("When reading publicly it should omit firmware", func(t *testing.T) {
		public, err := manager.Read(Desired)
		require.NoError(t, err)
		requirePublicSpecOmitsFirmware(t, public)
	})

	t.Run("When writing publicly it should preserve privately stored firmware", func(t *testing.T) {
		public := newVersionedDevice("2")
		public.Spec = &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: "image-v2"}}

		require.NoError(t, manager.write(ctx, Desired, public, audit.ReasonSync))

		stored, err := manager.ReadPrivate(Desired)
		require.NoError(t, err)
		require.Equal(t, "image-v2", stored.Spec.Os.Image)
		require.Equal(t, firmware, stored.Spec.Firmware)
	})
}

func TestGetDesiredPreservesFirmwareFromPrivateWatcher(t *testing.T) {
	ctx := context.Background()
	logger := log.NewPrefixLogger("test")
	policyManager := policy.NewManager(logger)
	cache := newCache(logger)
	root := t.TempDir()
	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(root)),
		fileio.NewWriter(fileio.WithWriterRootDir(root)),
	)
	manager := &manager{
		log:              logger,
		deviceReadWriter: rw,
		desiredPath:      "desired.json",
		cache:            cache,
		watcher:          newWatcher(),
		privateWatcher:   newPrivateWatcher(),
		privateCache:     make(map[Type]*domain.Device),
		policyManager:    policyManager,
		queue: newQueueManager(
			defaultSpecQueueMaxSize,
			defaultSpecRequeueMaxRetries,
			defaultSpecPollConfig,
			policyManager,
			cache,
			logger,
		),
	}

	current := testPrivateDevice("1", "image-v1", testFirmwareSpec())
	require.NoError(t, manager.writePrivate(ctx, Desired, current, audit.ReasonSync))

	firmware := testFirmwareSpec()
	firmware.RetryGeneration = int64Ptr(7)
	incoming := testPrivateDevice("2", "image-v2", firmware)
	public := convertv1beta1.NewDeviceConverter().FromDomain(incoming)
	require.NotNil(t, public)
	requirePublicSpecOmitsFirmware(t, public)

	require.NoError(t, manager.privateWatcher.(*privateWatcher).buffer.Push(incoming))
	require.NoError(t, manager.watcher.(*watcher).buffer.Push(public))

	desired, requeue, err := manager.GetDesired(ctx)
	require.NoError(t, err)
	require.False(t, requeue)
	require.Equal(t, "2", desired.Version())
	requirePublicSpecOmitsFirmware(t, desired)

	stored, err := manager.ReadPrivate(Desired)
	require.NoError(t, err)
	require.Equal(t, firmware, stored.Spec.Firmware)
}

func testFirmwareSpec() *domain.FirmwareSpec {
	return &domain.FirmwareSpec{
		RetryGeneration: int64Ptr(2),
		Updater: domain.FirmwareUpdaterSpec{
			Name:    "vendor-updater",
			Version: "1.2.3",
			Config:  map[string]any{"channel": "stable"},
		},
	}
}

func testPrivateDevice(version, image string, firmware *domain.FirmwareSpec) *domain.Device {
	device := newVersionedDomainDevice(version)
	device.Spec.Os = &v1beta1.DeviceOsSpec{Image: image}
	device.Spec.Firmware = firmware
	return device
}

func requirePublicSpecOmitsFirmware(t *testing.T, device *v1beta1.Device) {
	t.Helper()
	data, err := json.Marshal(device)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"firmware"`)
}

func int64Ptr(value int64) *int64 {
	return &value
}
