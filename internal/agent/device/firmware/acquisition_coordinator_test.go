package firmware

import (
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestAcquisitionCancellationWithoutQualification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pending  bool
		target   *api.Device
		wantHold bool
	}{
		{name: "When the desired spec removes the target it should retire the attempt", target: &api.Device{Spec: &api.DeviceSpec{}}},
		{name: "When the desired spec still has the target it should keep the attempt", wantHold: true,
			target: &api.Device{Spec: &api.DeviceSpec{Firmware: &api.FirmwareSpec{}}}},
		{name: "When the desired spec is unavailable it should keep the attempt", wantHold: true},
		{name: "When the attempt is interrupted it should hold before fetching", pending: true, wantHold: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(dataDir)), fileio.NewWriter(fileio.WithWriterRootDir(dataDir)))
			retention := NewRetention("/", rw, log.NewPrefixLogger("test"))
			cache, err := retention.openCache(true)
			require.NoError(t, err)
			defer cache.Close()
			pkg := policy.Hash([]byte("package"))
			pin := Pin{AttemptID: acquisitionAttemptPrefix + "test", Role: PinRoleActive, Reference: "registry.test/updater@" + pkg,
				PackageDigest: pkg, DescriptorDigest: policy.Hash([]byte("descriptor")), ManifestDigest: policy.Hash([]byte("manifest")),
				PayloadDir: strings.TrimPrefix(pkg, "sha256:"), Limits: DefaultExtractionCeilings()}
			require.NoError(t, writeRegistry(cache.firmware, []Pin{pin}))
			store := phaseRecordStore{dir: cache.firmware, attemptID: pin.AttemptID}
			if tc.pending {
				binding := phaseIdentity{AttemptID: pin.AttemptID, DescriptorDigest: pin.DescriptorDigest}
				require.NoError(t, store.save(phaseRecord{AttemptID: pin.AttemptID, Binding: phaseBinding(binding), Pending: &binding, Dispatches: 1}))
			}
			coordinator := &AcquisitionCoordinator{readiness: &ReadinessManager{}, retention: retention}
			hold, message := coordinator.Reconcile(t.Context(), tc.target)
			require.Equal(t, tc.wantHold, hold)
			if tc.pending {
				require.Equal(t, "AttemptStateUnavailable", message)
			}
			pins, err := retention.Pins()
			require.NoError(t, err)
			record, err := store.load()
			require.NoError(t, err)
			require.Equal(t, !tc.wantHold, record.Retired)
			require.Equal(t, tc.pending, record.Pending != nil)
			require.Equal(t, tc.wantHold, len(pins) != 0)
		})
	}
}
