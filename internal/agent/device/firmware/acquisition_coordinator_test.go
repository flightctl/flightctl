package firmware

import (
	"context"
	"errors"
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

type acquisitionRenderFunc func(context.Context, string, string, int64) (*api.Device, firmwaretransport.Binding, error)

func (f acquisitionRenderFunc) GetAcquisitionRender(ctx context.Context, name, boot string, sequence int64) (*api.Device, firmwaretransport.Binding, error) {
	return f(ctx, name, boot, sequence)
}

func TestAcquisitionCancellationWithoutQualification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pending     bool
		unavailable bool
		wantHold    bool
		wantCalls   int
	}{
		{name: "When the fresh render removes the target it should retire the attempt", wantCalls: 1},
		{name: "When the service withholds the target it should keep the attempt", unavailable: true, wantHold: true, wantCalls: 1},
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
			calls := 0
			coordinator := &AcquisitionCoordinator{name: "device", readiness: &ReadinessManager{}, retention: retention,
				client: acquisitionRenderFunc(func(_ context.Context, name, boot string, sequence int64) (*api.Device, firmwaretransport.Binding, error) {
					calls++
					require.Equal(t, "device", name)
					require.Empty(t, boot)
					require.Zero(t, sequence)
					if tc.unavailable {
						return nil, firmwaretransport.Binding{}, errors.New("render unavailable")
					}
					return &api.Device{Spec: &api.DeviceSpec{}}, firmwaretransport.Binding{}, nil
				})}
			hold, message := coordinator.Reconcile(t.Context())
			require.Equal(t, tc.wantHold, hold)
			require.Equal(t, tc.wantCalls, calls)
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
