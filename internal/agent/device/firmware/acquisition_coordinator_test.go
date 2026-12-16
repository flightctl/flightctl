package firmware

import (
	"encoding/json"
	"math"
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

func TestAcquisitionCoordinatorAuthDispatchState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		authCap bool
		rev     int64
		pending bool
		failed  bool
		rev3    bool
		want    AuthDispatchState
	}{
		{name: "When rev2 complete with auth capability it should be eligible",
			authCap: true, rev: 2, want: AuthDispatchEligible},
		{name: "When rev2 complete without auth capability it should be not ready",
			authCap: false, rev: 2, want: AuthDispatchNotReady},
		{name: "When rev1 only it should be not ready",
			authCap: true, rev: 1, want: AuthDispatchNotReady},
		{name: "When rev2 with pending dispatch it should be pending",
			authCap: true, rev: 2, pending: true, want: AuthDispatchPending},
		{name: "When rev2 with failed auth result it should be failed",
			authCap: true, rev: 2, failed: true, want: AuthDispatchFailed},
		{name: "When rev3 accepted it should be complete",
			authCap: true, rev: 3, rev3: true, want: AuthDispatchComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := phaseRecord{
				AttemptID:  "test-attempt",
				Dispatches: 1,
			}
			if tc.rev >= 1 {
				record.Acquisition = &phaseAcquisitionRecord{Complete: tc.rev >= 2}
				record.Checkpoint = &phaseCheckpoint{
					Format:   "nvidia-orin-selection/v1",
					Revision: tc.rev,
					Bytes:    []byte(`{"step":1}`),
					Digest:   policy.Hash([]byte(`{"step":1}`)),
				}
			}
			if tc.pending {
				id := phaseIdentity{AttemptID: "test-attempt", AuthenticatedOperation: true}
				record.Pending = &id
			}
			if tc.failed {
				failResult := phaseResult{Kind: phaseFailed, Identity: phaseIdentity{
					AttemptID: "test-attempt", AuthenticatedOperation: true,
					CheckpointRevision: 3,
				}}
				accepted, _ := json.Marshal(failResult)
				record.Accepted = accepted
				record.acceptedIdentity = failResult.Identity
			}
			if tc.rev3 {
				record.Checkpoint.Revision = 3
				record.acceptedIdentity = phaseIdentity{
					AttemptID: "test-attempt", AuthenticatedOperation: true,
					CheckpointRevision: 3,
				}
				rev3Result := phaseResult{Kind: phaseCheckpointResult, Identity: record.acceptedIdentity}
				accepted, _ := json.Marshal(rev3Result)
				record.Accepted = accepted
			}

			got := ClassifyAuthState(&record, tc.authCap)
			require.Equal(t, tc.want, got, "auth dispatch state")
		})
	}
}

func TestAcquisitionCoordinatorAuthCeiling(t *testing.T) {
	t.Run("When auth capable the ceiling should be 2+MaxAttempts", func(t *testing.T) {
		ceiling, err := AuthDispatchCeiling(3, true)
		require.NoError(t, err)
		require.Equal(t, 5, ceiling) // 2 + 3
	})

	t.Run("When not auth capable the ceiling should be 1+MaxAttempts", func(t *testing.T) {
		ceiling, err := AuthDispatchCeiling(3, false)
		require.NoError(t, err)
		require.Equal(t, 4, ceiling) // 1 + 3
	})

	t.Run("When overflow it should return error", func(t *testing.T) {
		_, err := AuthDispatchCeiling(math.MaxInt, true)
		require.Error(t, err)
	})
}

func TestSaveAuthExpectationRetrySemantics(t *testing.T) {
	dataDir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(dataDir)), fileio.NewWriter(fileio.WithWriterRootDir(dataDir)))
	retention := NewRetention("/", rw, log.NewPrefixLogger("test"))
	cache, err := retention.openCache(true)
	require.NoError(t, err)
	defer cache.Close()

	attemptID := acquisitionAttemptPrefix + "auth-retry"
	cpBytes := []byte(`{"format":"nvidia-orin-selection/v1","revision":2,"bytes":null,"digest":"` + policy.Hash([]byte("rev2")) + `"}`)
	store := phaseRecordStore{dir: cache.firmware, attemptID: attemptID}
	require.NoError(t, store.save(phaseRecord{
		AttemptID:  attemptID,
		Dispatches: 2,
		Binding:    phaseBinding(phaseIdentity{AttemptID: attemptID, DescriptorDigest: policy.Hash([]byte("d"))}),
		Acquisition: &phaseAcquisitionRecord{
			Complete:             true,
			SelectionInputDigest: policy.Hash([]byte("selection")),
			Repositories:         []string{"firmware-artifacts"},
			SourceIdentityDigest: policy.Hash([]byte("source")),
			GrantDigest:          policy.Hash([]byte("grant")),
		},
		CheckpointRaw: cpBytes,
	}))

	coordinator := &AcquisitionCoordinator{retention: retention}
	mk := func(callID, inputDigest string) *AuthExpectation {
		return &AuthExpectation{
			Version: authExpectationVersion, Format: "nvidia-orin-selection/v1",
			Rev2Digest: policy.Hash(cpBytes), SelectionDigest: policy.Hash([]byte("selection")),
			AttemptBinding: attemptID, CallID: callID, AuthInputDigest: inputDigest,
			ExpectedDigests: map[string]ExpectedPayloadSet{
				policy.Hash([]byte("cap")): {Payloads: []ExpectedPayload{{Component: "sys", TargetGUID: "guid", BSPVersion: "1.0"}}},
			},
		}
	}

	require.NoError(t, coordinator.saveAuthExpectation(attemptID, mk("3", policy.Hash([]byte("input-1")))))

	// A retry after an undispatched failure replaces the stale expectation.
	second := mk("3", policy.Hash([]byte("input-2")))
	require.NoError(t, coordinator.saveAuthExpectation(attemptID, second))
	loaded, err := store.load()
	require.NoError(t, err)
	require.Equal(t, second.AuthInputDigest, loaded.AuthExpect.AuthInputDigest)

	// A different call identity must not replace the retained expectation.
	require.Error(t, coordinator.saveAuthExpectation(attemptID, mk("4", policy.Hash([]byte("input-3")))))

	// Once an auth dispatch is pending the expectation is immutable.
	pending := phaseIdentity{AttemptID: attemptID, Action: phasePrepare, AuthenticatedOperation: true, CallID: "3"}
	loaded.Pending = &pending
	require.NoError(t, store.save(loaded))
	require.Error(t, coordinator.saveAuthExpectation(attemptID, mk("3", policy.Hash([]byte("input-4")))))
}

func TestAcquisitionCoordinatorAuthHold(t *testing.T) {
	// Verify the auth state classification across different record shapes.
	// This tests the in-memory classification which the coordinator's prepare
	// method uses after loading the record. The disk-backed round-trip of
	// auth-eligible records with completed acquisition is exercised through
	// TestPhaseRunnerAuthDispatch which saves/loads through the full runner.
	t.Run("When eligible with auth cap it should classify eligible", func(t *testing.T) {
		record := phaseRecord{
			AttemptID:  "test-attempt",
			Dispatches: 2,
			Acquisition: &phaseAcquisitionRecord{
				Complete:             true,
				SelectionInputDigest: policy.Hash([]byte("selection")),
				Repositories:         []string{"firmware-artifacts"},
				SourceIdentityDigest: policy.Hash([]byte("source")),
				GrantDigest:          policy.Hash([]byte("grant")),
			},
			Checkpoint: &phaseCheckpoint{
				Format: "nvidia-orin-selection/v1", Revision: 2,
				Bytes: []byte(`{"step":2}`), Digest: policy.Hash([]byte(`{"step":2}`)),
			},
		}
		require.Equal(t, AuthDispatchEligible, ClassifyAuthState(&record, true))
		require.Equal(t, AuthDispatchNotReady, ClassifyAuthState(&record, false))
	})
}
