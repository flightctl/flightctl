package status

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/stretchr/testify/require"
)

func newTestVersionState(t *testing.T) (*VersionState, fileio.ReadWriter, string) {
	t.Helper()
	dataDir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	return NewVersionState(rw, dataDir), rw, dataDir
}

func requireVersionFile(t *testing.T, rw fileio.ReadWriter, path, want string) {
	t.Helper()
	data, err := rw.ReadFileLimited(path, 19)
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

func fixedStoredVersion(version int64, calls *int) func(context.Context) (int64, error) {
	return func(context.Context) (int64, error) {
		if calls != nil {
			*calls++
		}
		return version, nil
	}
}

func TestVersionStateReservesRangeAboveStoredVersion(t *testing.T) {
	state, rw, _ := newTestVersionState(t)
	storedCalls := 0

	version, err := state.Next(context.Background(), fixedStoredVersion(5, &storedCalls))
	require.NoError(t, err)
	require.Equal(t, int64(4294967297), version)
	require.Equal(t, 1, storedCalls)
	// The pending watermark is on disk before the first value is handed out.
	requireVersionFile(t, rw, state.path, "-4294967296")

	version, err = state.Next(context.Background(), fixedStoredVersion(5, &storedCalls))
	require.NoError(t, err)
	require.Equal(t, int64(4294967298), version)
	require.Equal(t, 1, storedCalls, "a reserved range must not read the stored version again")

	require.NoError(t, state.Persist())
	requireVersionFile(t, rw, state.path, "4294967298")
}

func TestVersionStateAdoptsLegacyBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		legacy  string
		stored  int64
		want    int64
		comment string
	}{
		{
			name:   "When the legacy boundary is positive it should reserve above it",
			legacy: "4294967396",
			stored: 4294967396,
			want:   8589934593,
		},
		{
			name:   "When the legacy boundary is a pending watermark it should reserve above its absolute value",
			legacy: "-4294967296",
			stored: 100,
			want:   8589934593,
		},
		{
			name:   "When the stored version is above the legacy boundary it should reserve above the stored version",
			legacy: "7",
			stored: 8589934600,
			want:   12884901889,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, rw, dataDir := newTestVersionState(t)
			legacyPath := filepath.Join(dataDir, "firmware", "report-sequence")
			require.NoError(t, rw.WriteFileDurable(legacyPath, []byte(tc.legacy), 0o700, 0o600))

			version, err := state.Next(context.Background(), fixedStoredVersion(tc.stored, nil))
			require.NoError(t, err)
			require.Equal(t, tc.want, version)
			requireVersionFile(t, rw, state.path, strconv.FormatInt(-(tc.want-1), 10))
			requireVersionFile(t, rw, legacyPath, tc.legacy)
		})
	}
}

func TestVersionStatePrefersNewBoundaryFile(t *testing.T) {
	state, rw, dataDir := newTestVersionState(t)
	require.NoError(t, rw.WriteFileDurable(state.path, []byte("7"), 0o700, 0o600))
	require.NoError(t, rw.WriteFileDurable(filepath.Join(dataDir, "firmware", "report-sequence"), []byte("4294967396"), 0o700, 0o600))

	version, err := state.Next(context.Background(), fixedStoredVersion(7, nil))
	require.NoError(t, err)
	require.Equal(t, int64(4294967297), version)
}

func TestVersionStateReservesAtRangeEnd(t *testing.T) {
	state, rw, _ := newTestVersionState(t)
	require.NoError(t, rw.WriteFileDurable(state.path, []byte("8589934591"), 0o700, 0o600))

	version, err := state.Next(context.Background(), fixedStoredVersion(200, nil))
	require.NoError(t, err)
	require.Equal(t, int64(8589934593), version)
}

func TestVersionStateForceReserve(t *testing.T) {
	state, _, _ := newTestVersionState(t)
	version, err := state.Next(context.Background(), fixedStoredVersion(10, nil))
	require.NoError(t, err)
	require.Equal(t, int64(4294967297), version)

	state.ForceReserve()
	version, err = state.Next(context.Background(), fixedStoredVersion(4294967396, nil))
	require.NoError(t, err)
	require.Equal(t, int64(8589934593), version)
}

func TestVersionStatePersistWithoutBoundary(t *testing.T) {
	state, _, _ := newTestVersionState(t)
	require.NoError(t, state.Persist())
	_, err := os.Stat(state.path)
	require.True(t, errors.Is(err, os.ErrNotExist))
}

func TestVersionStateWipeRemovesStateAndStopsPersisting(t *testing.T) {
	state, rw, _ := newTestVersionState(t)
	_, err := state.Next(context.Background(), fixedStoredVersion(5, nil))
	require.NoError(t, err)
	require.NoError(t, state.Persist())
	requireVersionFile(t, rw, state.path, "4294967297")

	require.NoError(t, state.Wipe())
	_, err = os.Stat(state.path)
	require.True(t, errors.Is(err, os.ErrNotExist))

	_, err = state.Next(context.Background(), fixedStoredVersion(5, nil))
	require.ErrorIs(t, err, errStatusVersionWiped)
	require.NoError(t, state.Persist())
	_, err = os.Stat(state.path)
	require.True(t, errors.Is(err, os.ErrNotExist), "a wiped state must not recreate its file")
}

func TestVersionStateRejectsInvalidBoundaryFiles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		content    string
		legacyFile bool
		want       string
	}{
		{name: "When the new boundary is not a number it should fail", content: "invalid", want: "invalid agent status version"},
		{name: "When the new boundary is above the maximum it should fail", content: "9007199254740992", want: "invalid agent status version"},
		{name: "When the new boundary is below the minimum it should fail", content: "-9007199254740992", want: "invalid agent status version"},
		{name: "When the legacy boundary is not a number it should fail", content: "invalid", legacyFile: true, want: "invalid legacy firmware report sequence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, rw, dataDir := newTestVersionState(t)
			path := state.path
			if tc.legacyFile {
				path = filepath.Join(dataDir, "firmware", "report-sequence")
			}
			require.NoError(t, rw.WriteFileDurable(path, []byte(tc.content), 0o700, 0o600))

			_, err := state.Next(context.Background(), fixedStoredVersion(100, nil))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestVersionStateRejectsInvalidStoredVersion(t *testing.T) {
	for _, stored := range []int64{-1, maxAgentStatusVersion + 1} {
		t.Run(strconv.FormatInt(stored, 10), func(t *testing.T) {
			state, _, _ := newTestVersionState(t)
			_, err := state.Next(context.Background(), fixedStoredVersion(stored, nil))
			require.ErrorContains(t, err, "invalid stored agent status version")
		})
	}
}

func TestVersionStateExhaustion(t *testing.T) {
	state, rw, _ := newTestVersionState(t)
	require.NoError(t, rw.WriteFileDurable(state.path, []byte("9007199254739968"), 0o700, 0o600))

	_, err := state.Next(context.Background(), fixedStoredVersion(0, nil))
	require.ErrorContains(t, err, "agent status version exhausted")
}

func TestVersionStateReadError(t *testing.T) {
	state, _, _ := newTestVersionState(t)
	require.NoError(t, os.MkdirAll(state.path, 0o700))

	_, err := state.Next(context.Background(), fixedStoredVersion(100, nil))
	require.ErrorContains(t, err, "read agent status version")
}

func TestVersionStateStoredVersionError(t *testing.T) {
	state, _, _ := newTestVersionState(t)
	want := errors.New("status read failed")
	_, err := state.Next(context.Background(), func(context.Context) (int64, error) { return 0, want })
	require.ErrorIs(t, err, want)
}
